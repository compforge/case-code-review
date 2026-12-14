package harness

import (
	"context"
	"errors"
	"fmt"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

func (r *piRun) project(ctx context.Context, history []chat.AgentMessage, artifacts chat.ArtifactReader) (chat.LLMRequest, error) {
	view, err := r.contextManager.Project(ctx, chat.ProjectInput{Messages: history, Artifacts: artifacts})
	if err != nil {
		return chat.LLMRequest{}, err
	}
	return chat.LLMRequest{
		Messages: chat.RepairMessageSequence(chat.ToMessages(view)),
		Tools:    r.specs,
		Config:   &chat.CallConfig{ThinkingLevel: chat.ThinkingLevel(r.spec.ReasoningEffort)},
	}, nil
}

func (r *piRun) compact(ctx context.Context, tokens int, op chat.ContextOperation) (bool, error) {
	artifacts := msg.NewMaterialSet(r.materials.ListArtifacts())
	r.compactions++
	id := chat.Execution{ID: fmt.Sprintf("%s-%d-%d", op, r.call.TurnIndex, r.compactions), Kind: chat.ExecutionKindCompact, TurnIndex: r.call.TurnIndex, Attempt: 1}
	reason := chat.CompactReasonThreshold
	if op == chat.ContextRecoverOverflow {
		reason = chat.CompactReasonOverflow
	}
	input := chat.CompactInput{Messages: r.history(), Artifacts: artifacts, ModelExecutor: r.executor, RequestTokens: &tokens,
		ProjectPrefix: func(ctx context.Context, prefix []chat.AgentMessage) ([]chat.Message, error) {
			req, err := r.project(ctx, prefix, artifacts)
			return req.Messages, err
		},
	}
	r.emit(chat.Event{Type: chat.EventContextPrepareStart, Execution: &id, ContextOperation: op})
	result, err := r.contextManager.Compact(chat.ContextWithExecution(ctx, id), input, reason)
	r.emit(chat.Event{Type: chat.EventContextPrepareEnd, Execution: &id, ContextOperation: op, Err: err})
	if errors.Is(err, compactor.ErrBudget) {
		return false, fmt.Errorf("%w: %w", chat.ErrContextBudgetExceeded, err)
	}
	if err != nil || !result.Changed {
		return false, err
	}
	// Keep the active tool declarations while replacing the accepted history.
	next := toolDeclarations(r.agent.MessagesSnapshot())
	r.agent.SetMessages(append(next, reviewInputs(result.Messages)...))
	clear(r.accepted)
	r.materials = artifacts
	r.contextManager.Sync(result.Messages)
	result.Compaction.Committed = true
	r.emit(chat.Event{Type: chat.EventContextCompacted, Execution: &id, Compaction: result.Compaction})
	return true, nil
}

// +spec=`Wait for threshold compaction before dispatch. Only a request that still fits may proceed after a failed summary. Retry provider overflow once after reducing history only if no output was published.`
// +link=component://docs/harness.md
func (r *piRun) request(ctx context.Context, stream *turnStream) (chat.ModelResult, error) {
	var zero chat.ModelResult
	window := r.contextManager.window
	for projection := 1; ; projection++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		coord := r.call
		projectionID := coord.WithAttempt(projection)
		callCtx := chat.ContextWithExecution(ctx, coord)
		r.emit(chat.Event{Type: chat.EventContextPrepareStart, Execution: &projectionID, ContextOperation: chat.ContextProject})
		req, err := r.project(callCtx, r.history(), r.materials)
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
			if projection == 1 && tokens >= r.contextManager.compactAt {
				changed, err := r.compact(ctx, tokens, chat.ContextCompact)
				if err != nil && tokens >= window {
					return zero, err
				}
				if changed {
					// Rebuild the actual provider input, including tool schemas.
					continue
				}
				if err := ctx.Err(); err != nil {
					return zero, err
				}
			}
			if tokens >= window {
				return zero, fmt.Errorf("%w: input=%d window=%d after compaction", chat.ErrContextBudgetExceeded, tokens, window)
			}
		}
		stream.terminal = nil
		result, err := r.executor.Call(callCtx, r.model, chat.ModelExecution{Execution: coord, Request: req, Artifacts: r.materials, OnStream: stream.forward})
		if err == nil || stream.published || window == 0 || !chat.IsContextOverflow(err) || coord.Attempt > 1 {
			return result, err
		}
		changed, compactErr := r.compact(ctx, tokens, chat.ContextRecoverOverflow)
		if compactErr != nil {
			return zero, compactErr
		}
		if !changed {
			return zero, err
		}
		r.call.Attempt++
	}
}
