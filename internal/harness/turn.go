package harness

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
	memory "github.com/qiankunli/case-code-review/internal/transcript/memory"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
)

const wrapUpTimeReserve = 90 * time.Second
const wrapUpTurnReserve = 2

// Reasoning and structured result arguments both consume output. A recent short
// reply must not shrink the completion allowance to almost zero.
const wrapUpOutputFloor = 4096

type tokenAllowance interface {
	Remaining() (tokens int64, limited bool)
}

// turnController owns per-turn injections and convergence state. ContextManager
// only projects and compacts messages; business-neutral turn timing belongs to
// the Execution lifecycle at PiG's PrepareRequest boundary.
type turnController struct {
	maxTurns       int
	wrapUpAfter    int
	wrapUpAt       time.Time
	wrapUpDeadline func() time.Time
	currentTurn    int
	wrapUpPrompt   string
	scope          recording.Scope
	provider       TurnContextProvider
	budget         tokenAllowance
	history        *recording.Review
	maxOutput      int
	toolTokens     int
	outputs        [3]int64
	outputIndex    int

	mu            sync.Mutex
	wrapUpIssued  bool
	wrapUpPending bool
}

func newTurnController(spec ExecutionSpec) *turnController {
	budget, _ := spec.ChatModel.(tokenAllowance)
	schemas, _ := json.Marshal(spec.ToolDefs)
	return &turnController{
		budget:         budget,
		history:        spec.Session,
		maxOutput:      spec.MaxTokens,
		toolTokens:     llm.CountTokens(string(schemas)),
		maxTurns:       spec.MaxTurns,
		wrapUpAfter:    spec.WrapUpAfterTurns,
		wrapUpAt:       spec.WrapUpAt,
		wrapUpDeadline: spec.WrapUpDeadline,
		wrapUpPrompt:   spec.WrapUpPrompt,
		scope:          spec.Scope,
		provider:       spec.TurnContext,
	}
}

func (c *turnController) BeforeTurn(
	ctx context.Context,
	turn chat.BeforeTurnContext,
) ([]chat.AgentMessage, error) {
	c.mu.Lock()
	c.currentTurn = turn.TurnIndex
	c.mu.Unlock()
	var messages []chat.AgentMessage
	if c.provider != nil {
		messages = append(messages, c.provider.PullTurnContext(ctx, c.scope)...)
	}
	contextMessages := append(append([]chat.AgentMessage(nil), turn.Context.Messages...), messages...)
	c.shouldWrapUp(ctx, turn.TurnIndex, contextMessages)
	if c.takeReminder() {
		messages = append(messages, msg.FixedText("user", c.wrapUpPrompt))
	}
	return rawMessages(messages), nil
}

func (c *turnController) WrapUpIssued() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wrapUpIssued
}

// modelDeadline snapshots the exploration boundary for one physical request.
// Later budget updates apply to subsequent requests; in-flight contexts keep
// their original deadline. Zero leaves the caller's context unchanged.
func (c *turnController) modelDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wrapUpIssued || c.wrapUpPrompt == "" {
		return time.Time{}
	}
	if c.wrapUpDeadline != nil {
		return c.wrapUpDeadline()
	}
	return c.wrapUpAt
}

func (c *turnController) observeUsage(usage *chat.Usage) {
	if usage == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outputs[c.outputIndex%len(c.outputs)] = int64(usage.Output)
	c.outputIndex++
}

func (c *turnController) shouldWrapUp(ctx context.Context, turnIndex int, messages []chat.AgentMessage) bool {
	if c.wrapUpPrompt == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wrapUpIssued {
		return false
	}

	wrapUpAt := c.wrapUpAt
	if c.wrapUpDeadline != nil {
		wrapUpAt = c.wrapUpDeadline()
	}
	plannedWrapUp := c.wrapUpAfter > 0 && turnIndex > c.wrapUpAfter
	nearTurnLimit := c.maxTurns > 0 && c.maxTurns-turnIndex+1 <= wrapUpTurnReserve
	timeLeft := time.Duration(0)
	nearDeadline := false
	if deadline, ok := ctx.Deadline(); ok {
		timeLeft = time.Until(deadline)
		// Explicit budgets own the reserve; a shorter caller deadline still wins.
		nearDeadline = (wrapUpAt.IsZero() || deadline.Before(wrapUpAt)) && timeLeft < wrapUpTimeReserve
	}
	var reasons []string
	if plannedWrapUp {
		reasons = append(reasons, "investigation_turns")
	}
	if nearTurnLimit {
		reasons = append(reasons, "turn_limit")
	}
	if !wrapUpAt.IsZero() && !time.Now().Before(wrapUpAt) {
		reasons = append(reasons, "investigation_time")
	}
	if nearDeadline {
		reasons = append(reasons, "deadline")
	}
	var remaining, investigation, wrapUp int64
	var limited bool
	if c.budget != nil {
		remaining, limited = c.budget.Remaining()
		if limited {
			investigation, wrapUp = c.forecast(messages)
			if remaining <= investigation+wrapUp {
				reasons = append(reasons, "token_budget")
			}
		}
	}
	if len(reasons) > 0 {
		c.wrapUpIssued = true
		c.wrapUpPending = true
		if c.history != nil {
			c.history.WriteArtifactContext(ctx, "wrap_up", map[string]any{
				"scope_id": c.scope.ID, "turn": turnIndex, "reasons": reasons,
				"remaining_time_ms": timeLeft.Milliseconds(), "token_limited": limited,
				"investigation_deadline": wrapUpAt,
				"remaining_tokens":       remaining, "investigation_tokens": investigation, "wrap_up_tokens": wrapUp,
			})
		}
		return true
	}
	return false
}

// forecast runs before this turn's compaction. The existing estimator anchors on
// reported input usage and counts subsequent messages; after a committed compact
// it estimates the new baseline instead. Per-tool view limits avoid counting raw
// evidence that cannot reach the model. Cross-message dedup can reduce it further,
// so this is a conservative forecast, not a reservation or a billing ceiling.
func (c *turnController) forecast(messages []chat.AgentMessage) (investigation, wrapUp int64) {
	estimate := memory.EstimateContextTokens(msg.LimitToolMessages(messages))
	input := int64(estimate.Tokens)
	if estimate.UsageTokens == 0 {
		input += int64(c.toolTokens)
	}
	output := int64(wrapUpOutputFloor)
	for _, tokens := range c.outputs {
		output = max(output, tokens)
	}
	if c.maxOutput > 0 {
		output = min(output, int64(c.maxOutput))
	}
	investigation = input + output
	// The next assistant answer itself becomes input to the final request. Future
	// tool output is unknown; shared concurrent calls and summary calls can also
	// spend the remaining allowance, which the client still checks at admission.
	wrapUp = input + 2*output + int64(llm.CountTokens(c.wrapUpPrompt))
	return investigation, wrapUp
}

// checkTime closes tool admission when an in-flight model/tool call crosses the
// exploration boundary. The next model turn receives the ordinary wrap-up prompt.
func (c *turnController) checkTime(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wrapUpAt := c.wrapUpAt
	if c.wrapUpDeadline != nil {
		wrapUpAt = c.wrapUpDeadline()
	}
	if c.wrapUpIssued || c.wrapUpPrompt == "" || wrapUpAt.IsZero() || time.Now().Before(wrapUpAt) {
		return
	}
	c.wrapUpIssued, c.wrapUpPending = true, true
	if c.history != nil {
		c.history.WriteArtifactContext(ctx, "wrap_up", map[string]any{
			"scope_id": c.scope.ID, "turn": c.currentTurn, "reasons": []string{"investigation_time"},
			"investigation_deadline": wrapUpAt,
		})
	}
}

// finishExploration also handles a snapshotted model deadline whose dynamic
// source moved while the request was in flight: an expired call cannot resume
// exploration merely because the next request would have a later boundary.
func (c *turnController) finishExploration(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wrapUpIssued {
		return
	}
	c.wrapUpIssued, c.wrapUpPending = true, true
	if c.history != nil {
		c.history.WriteArtifactContext(ctx, "wrap_up", map[string]any{
			"scope_id": c.scope.ID, "turn": c.currentTurn,
			"reasons": []string{"investigation_time"}, "trigger": "model_deadline",
		})
	}
}

func (c *turnController) takeReminder() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := c.wrapUpPending
	c.wrapUpPending = false
	return pending
}
