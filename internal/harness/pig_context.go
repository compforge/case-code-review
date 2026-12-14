package harness

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// A speculative replacement is valid for an append-only prefix. The run
// consumes or drains it before another rewrite or a Lane handoff.
type compactResult struct {
	candidate  chat.ContextCommitResult
	prefix     int
	err        error
	coordinate chat.Execution
}

func (r *piRun) project(ctx context.Context, history []chat.AgentMessage, artifacts chat.ArtifactReader) (chat.LLMRequest, error) {
	view, err := r.contextManager.Project(ctx, chat.ProjectInput{Messages: history, Artifacts: artifacts})
	if err != nil {
		return chat.LLMRequest{}, err
	}
	if id, ok := chat.ExecutionFromContext(ctx); ok && id.Kind == chat.ExecutionKindModel && id.ParentID == "" {
		r.emit(chat.Event{Type: chat.EventContextProjected, Execution: &id, ContextItems: chat.CollectContextItems(view)})
	}
	return chat.LLMRequest{
		Messages: chat.RepairMessageSequence(chat.ToMessages(view)),
		Tools:    r.specs,
		Config:   &chat.CallConfig{ThinkingLevel: chat.ThinkingLevel(r.spec.ReasoningEffort)},
	}, nil
}

func (r *piRun) compact(ctx context.Context, tokens int, op chat.ContextOperation) func() compactResult {
	history := slices.Clone(r.state.Messages)
	artifacts := msg.NewMaterialSet(r.materials.ListArtifacts())
	r.compactions++
	id := chat.Execution{ID: fmt.Sprintf("%s-%d-%d", op, r.call.TurnIndex, r.compactions), Kind: chat.ExecutionKindCompact, TurnIndex: r.call.TurnIndex, Attempt: 1}
	reason := chat.CompactReasonThreshold
	if op == chat.ContextRecoverOverflow {
		reason = chat.CompactReasonOverflow
	}
	input := chat.CompactInput{Messages: history, Artifacts: artifacts, ModelExecutor: r.executor, RequestTokens: &tokens,
		BuildRequest: func(ctx context.Context, prefix []chat.AgentMessage) (chat.LLMRequest, error) {
			return r.project(ctx, prefix, artifacts)
		},
	}
	return func() compactResult {
		r.emit(chat.Event{Type: chat.EventContextPrepareStart, Execution: &id, ContextOperation: op})
		candidate, err := r.contextManager.Compact(chat.ContextWithExecution(ctx, id), input, reason)
		r.emit(chat.Event{Type: chat.EventContextPrepareEnd, Execution: &id, ContextOperation: op, Err: err})
		candidate.Artifacts = artifacts.ListArtifacts()
		return compactResult{candidate: candidate, prefix: len(history), err: err, coordinate: id}
	}
}

func (r *piRun) apply(c compactResult) error {
	if errors.Is(c.err, compactor.ErrBudget) {
		return fmt.Errorf("%w: %w", chat.ErrContextBudgetExceeded, c.err)
	}
	if c.err != nil || !c.candidate.Changed {
		return c.err
	}
	// A summary may finish while a later turn appends messages and materials.
	// Publish the staged prefix atomically with all observations since its cut.
	tail := r.state.Messages[c.prefix:]
	materials := msg.NewMaterialSet(c.candidate.Artifacts)
	materials.Observe(tail)
	r.state.Messages = slices.Concat(c.candidate.Messages, tail)
	r.materials = materials
	r.contextManager.Sync(r.state.Messages)
	info := c.candidate.Compaction
	info.Committed = true
	r.emit(chat.Event{Type: chat.EventContextCompacted, Execution: &c.coordinate, Compaction: info})
	return nil
}

// +spec=`Below the hard limit summaries may overlap the model call. At the hard limit reproject the accepted history before dispatch, including tool schemas.`
// +link=component://docs/harness.md
func (r *piRun) request(ctx context.Context) (chat.ModelResult, error) {
	var zero chat.ModelResult
	if r.background != nil {
		select {
		case result := <-r.background:
			r.background = nil
			// Failed speculative work has already been recorded. It must
			// not reject a conversation which still fits its budget.
			if result.err == nil {
				if err := r.apply(result); err != nil {
					return zero, err
				}
			}
		default:
		}
	}
	window := r.contextManager.window
	compressed := false
	for projection := 1; ; projection++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		coord := r.call
		projectionID := coord.WithAttempt(projection)
		callCtx := chat.ContextWithExecution(ctx, coord)
		r.emit(chat.Event{Type: chat.EventContextPrepareStart, Execution: &projectionID, ContextOperation: chat.ContextProject})
		req, err := r.project(callCtx, r.state.Messages, r.materials)
		r.emit(chat.Event{Type: chat.EventContextPrepareEnd, Execution: &projectionID, ContextOperation: chat.ContextProject, Err: err})
		if err != nil {
			return zero, err
		}
		tokens := 0
		if window > 0 {
			tokens, err = chat.EstimateRequestTokens(req)
			if err != nil {
				return zero, err
			}
			if tokens >= window {
				if r.background != nil {
					result := <-r.background
					r.background = nil
					if err := r.apply(result); err != nil {
						return zero, err
					}
					continue
				}
				if compressed {
					return zero, fmt.Errorf("%w: input=%d window=%d after compaction", chat.ErrContextBudgetExceeded, tokens, window)
				}
				compressed = true
				result := r.compact(ctx, tokens, chat.ContextCompact)()
				if err := r.apply(result); err != nil {
					return zero, err
				}
				if !result.candidate.Changed {
					return zero, fmt.Errorf("%w: input=%d window=%d", chat.ErrContextBudgetExceeded, tokens, window)
				}
				continue
			}
			if !compressed && tokens >= r.contextManager.compactAt && r.background == nil {
				job := r.compact(r.ctx, tokens, chat.ContextBackgroundCompact)
				ch := make(chan compactResult, 1)
				r.background = ch
				go func() { ch <- job() }()
			}
		}
		result, err := r.executor.Call(callCtx, r.model, chat.ModelExecution{Execution: coord, Request: req, Artifacts: r.materials})
		if err == nil || window == 0 || !chat.IsContextOverflow(err) || coord.Attempt > 1 {
			return result, err
		}
		if r.background != nil {
			<-r.background
			r.background = nil
		}
		change := r.compact(ctx, tokens, chat.ContextRecoverOverflow)()
		if err := r.apply(change); err != nil {
			return zero, err
		}
		if !change.candidate.Changed {
			return zero, err
		}
		r.call.Attempt++
		compressed = true
	}
}
