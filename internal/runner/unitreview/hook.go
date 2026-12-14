package unitreview

import (
	"context"
	"fmt"
	"slices"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/config/template"
	"github.com/qiankunli/case-code-review/internal/harness"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/runner/finding"
	"github.com/qiankunli/case-code-review/internal/telemetry"
	"github.com/qiankunli/case-code-review/internal/unit/change"
)

// HypothesisHook turns each incremental submit_hypothesis call into one
// Runner-owned investigative result. Finding conversion remains deferred until Trial.
type HypothesisHook struct {
	WorkerPool   *harness.WorkerPool
	Session      *recording.Review
	ChangeLookup func(path string) *change.Change
	ChatModel    chat.ChatModel
	Template     template.Template
	Relocation   bool
	RecordUsage  func(*chat.Usage)
	// OnResolved runs after anchoring/relocation, when the
	// Hypothesis is stable enough to enter downstream Lane assignment.
	OnResolved func(Hypothesis)
	// BeginResolution registers accepted output with its Unit before asynchronous
	// relocation can race R1 completion. The returned context owns its deadline.
	BeginResolution func(string) (context.Context, func())
}

var _ harness.ToolHandler = (*HypothesisHook)(nil)

func (h *HypothesisHook) HandleTool(
	ctx context.Context,
	call harness.ToolRequest,
) (tool.TaskCheckpoint, bool) {
	if call.Tool != SubmitHypothesis {
		return tool.TaskCheckpoint{}, false
	}

	started := time.Now()
	telemetry.PrintToolCallStarted(call.Tool.Name(), call.Args)
	hypothesis, errMsg := ParseHypothesis(call.Args)
	if errMsg != "" {
		telemetry.RecordToolCall(ctx, call.Tool.Name(), time.Since(started), false)
		return tool.Of(errMsg), true
	}
	if !slices.Contains(call.Scope.Paths, hypothesis.Path) {
		telemetry.RecordToolCall(ctx, call.Tool.Name(), time.Since(started), false)
		return tool.Of(fmt.Sprintf("Error: path %q is outside this Unit. Verify the changed anchor and resubmit with one of %q. Discard the claim if none applies.", hypothesis.Path, call.Scope.Paths)), true
	}
	hypothesis.Alias = call.Alias
	hypothesis.OriginUnit = call.Scope.ID

	resolutionCtx := ctx
	resolved := func() {}
	if h.BeginResolution != nil {
		resolutionCtx, resolved = h.BeginResolution(call.Scope.ID)
	}
	resolveAndCollect := func(workCtx context.Context) {
		defer resolved()
		draft := FindingFor(hypothesis)
		var ch *change.Change
		if h.ChangeLookup != nil {
			ch = h.ChangeLookup(hypothesis.Path)
		}
		if ch != nil && !finding.ResolveComment(&draft, ch) &&
			h.Relocation && h.Template.ReLocationTask != nil && workCtx.Err() == nil {
			h.relocate(workCtx, call.Scope, &draft, ch)
		}
		hypothesis.Side = draft.Side
		hypothesis.OldPath = draft.OldPath
		hypothesis.StartLine = draft.StartLine
		hypothesis.EndLine = draft.EndLine
		hypothesis.ExistingCode = draft.ExistingCode
		hypothesis.Fingerprint = FingerprintFor(hypothesis)
		hypothesis.ID = IDFor(hypothesis)
		if h.OnResolved != nil {
			h.OnResolved(hypothesis)
		}
	}

	if h.WorkerPool != nil {
		asyncCtx := resolutionCtx
		var scope *recording.ReviewScope
		if h.Session != nil {
			scope = h.Session.GetOrCreateScope(call.Scope)
			scope.BeginAsync()
		}
		finishResolution := func() error {
			if scope != nil {
				defer scope.EndAsync()
			}
			resolveAndCollect(asyncCtx)
			telemetry.PrintToolCallFinished(call.Tool.Name(), time.Since(started))
			return nil
		}
		// A queued relocation must not hold its Unit open past the R1 deadline.
		// Preserve local anchoring and the accepted candidate; canceled context
		// skips model relocation and lets R2 use the remaining Unit allowance.
		h.WorkerPool.SubmitContext(asyncCtx, finishResolution, func() { _ = finishResolution() })
		telemetry.RecordToolCall(asyncCtx, call.Tool.Name(), time.Since(started), true)
		return tool.CompleteWith(HypothesisSubmitted), true
	}

	resolveAndCollect(resolutionCtx)
	duration := time.Since(started)
	telemetry.RecordToolCall(ctx, call.Tool.Name(), duration, true)
	telemetry.PrintToolCallFinished(call.Tool.Name(), duration)
	return tool.CompleteWith(HypothesisSubmitted), true
}

func (h *HypothesisHook) relocate(
	ctx context.Context,
	scope recording.Scope,
	draft *finding.Finding,
	ch *change.Change,
) {
	client := h.ChatModel
	if h.Session != nil {
		client = h.Session.GetOrCreateScope(scope).RecordingModel(client, recording.ReLocationTask)
	}
	_, response, _ := finding.ReLocateComment(
		ctx, draft, ch, client, h.Template.ReLocationTask, h.Template.CompletionTokenLimit(),
	)
	if response != nil && h.RecordUsage != nil {
		h.RecordUsage(response.Message.Usage)
	}
}
