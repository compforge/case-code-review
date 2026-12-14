package harness

import (
	"context"
	"errors"
	"fmt"

	pi "github.com/Pi-in-Go/PiG/agent"
	"github.com/Pi-in-Go/PiG/ai"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// Transform only the request view. The accepted history keeps raw materials.
func (r *piRun) transform(ctx context.Context, messages []pi.AgentMessage) ([]pi.AgentMessage, error) {
	view, err := r.project(ctx, r.messages(messages), 1)
	if err != nil {
		r.streamErr = err
		return nil, err
	}
	return append(toolDeclarations(messages), reviewInputs(view)...), nil
}

func (r *piRun) project(ctx context.Context, history []chat.AgentMessage, projection int) ([]chat.AgentMessage, error) {
	id := r.call.WithAttempt(projection)
	r.emit(chat.Event{Type: chat.EventContextPrepareStart, Execution: &id, ContextOperation: chat.ContextProject})
	view, err := r.contextManager.Project(chat.ContextWithExecution(ctx, r.call), chat.ProjectInput{Messages: history, Artifacts: r.materials})
	r.emit(chat.Event{Type: chat.EventContextPrepareEnd, Execution: &id, ContextOperation: chat.ContextProject, Err: err})
	return view, err
}

// Convert each projected entry to PiG AI. CCR retains the matching journal
// view for recording, token admission and endpoint-specific signature replay.
func (r *piRun) convert(messages []pi.AgentMessage) ([]ai.Message, error) {
	r.prepared = chat.RenderProjection(r.messages(messages))
	native, err := llm.PiMessages(r.prepared.Messages)
	if err != nil {
		r.streamErr = err
		return nil, err
	}
	return append(pi.ConvertToLLM(toolDeclarations(messages)), native...), nil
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
			view, err := r.contextManager.Project(ctx, chat.ProjectInput{Messages: prefix, Artifacts: artifacts})
			return chat.RenderProjection(view).Messages, err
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
func (r *piRun) request(ctx context.Context, stream *turnStream, native []ai.Message) (chat.LLMResponse, error) {
	var zero chat.LLMResponse
	window := r.contextManager.window
	for projection := 1; ; projection++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		coord := r.call
		callCtx := chat.ContextWithExecution(ctx, coord)

		if projection > 1 {
			view, err := r.project(ctx, r.history(), projection)
			if err != nil {
				return zero, err
			}
			r.prepared = chat.RenderProjection(view)
			native, err = llm.PiMessages(r.prepared.Messages)
			if err != nil {
				return zero, err
			}
		}
		req := chat.LLMRequest{PiMessages: native, Messages: r.prepared.Messages, Tools: r.specs, Config: &chat.CallConfig{ThinkingLevel: chat.ThinkingLevel(r.spec.ReasoningEffort)}}
		tokens := 0
		if window > 0 {
			var err error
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
		result, err := r.executor.Call(callCtx, r.model, chat.ModelExecution{Execution: coord, Request: req, Artifacts: r.materials, OnProgress: stream.forward})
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
