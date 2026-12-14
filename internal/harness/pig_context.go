package harness

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/compforge/agentgo"
	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
)

// A speculative replacement is valid for an append-only prefix. The run
// consumes or drains it before another rewrite or a Lane handoff.
type compactResult struct {
	candidate  agentgo.ContextCommitResult
	prefix     int
	err        error
	coordinate agentgo.Execution
}

func (r *piRun) project(ctx context.Context, history []agentgo.AgentMessage, artifacts agentgo.ArtifactReader) (agentgo.LLMRequest, error) {
	view, err := r.contextManager.Project(ctx, agentgo.ProjectInput{Messages: history, Artifacts: artifacts})
	if err != nil {
		return agentgo.LLMRequest{}, err
	}
	if id, ok := agentgo.ExecutionFromContext(ctx); ok && id.Kind == agentgo.ExecutionKindModel && id.ParentID == "" {
		r.emit(agentgo.Event{Type: agentgo.EventContextProjected, Execution: &id, ContextItems: agentgo.CollectContextItems(view)})
	}
	return agentgo.LLMRequest{
		Messages: agentgo.RepairMessageSequence(agentgo.ToMessages(view)),
		Tools:    r.specs,
		Config:   &agentgo.CallConfig{ThinkingLevel: agentgo.ThinkingLevel(r.spec.ReasoningEffort)},
	}, nil
}

func (r *piRun) compact(ctx context.Context, tokens int, op agentgo.ContextOperation) func() compactResult {
	history := slices.Clone(r.state.Messages)
	artifacts := msg.NewMaterialSet(r.materials.ListArtifacts())
	r.compactions++
	id := agentgo.Execution{ID: fmt.Sprintf("%s-%d-%d", op, r.call.TurnIndex, r.compactions), Kind: agentgo.ExecutionKindCompact, TurnIndex: r.call.TurnIndex, Attempt: 1}
	reason := agentgo.CompactReasonThreshold
	if op == agentgo.ContextRecoverOverflow {
		reason = agentgo.CompactReasonOverflow
	}
	input := agentgo.CompactInput{Messages: history, Artifacts: artifacts, ModelExecutor: r.executor, RequestTokens: &tokens,
		BuildRequest: func(ctx context.Context, prefix []agentgo.AgentMessage) (agentgo.LLMRequest, error) {
			return r.project(ctx, prefix, artifacts)
		},
	}
	return func() compactResult {
		r.emit(agentgo.Event{Type: agentgo.EventContextPrepareStart, Execution: &id, ContextOperation: op})
		candidate, err := r.contextManager.Compact(agentgo.ContextWithExecution(ctx, id), input, reason)
		r.emit(agentgo.Event{Type: agentgo.EventContextPrepareEnd, Execution: &id, ContextOperation: op, Err: err})
		candidate.Artifacts = artifacts.ListArtifacts()
		return compactResult{candidate: candidate, prefix: len(history), err: err, coordinate: id}
	}
}

func (r *piRun) apply(c compactResult) error {
	if errors.Is(c.err, compactor.ErrBudget) {
		return fmt.Errorf("%w: %w", agentgo.ErrContextBudgetExceeded, c.err)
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
	r.emit(agentgo.Event{Type: agentgo.EventContextCompacted, Execution: &c.coordinate, Compaction: info})
	return nil
}

// +spec=`Below the hard limit summaries may overlap the model call. At the hard limit reproject the accepted history before dispatch, including tool schemas.`
// +link=component://docs/harness.md
func (r *piRun) request(ctx context.Context) (agentgo.ModelResult, error) {
	var zero agentgo.ModelResult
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
		callCtx := agentgo.ContextWithExecution(ctx, coord)
		r.emit(agentgo.Event{Type: agentgo.EventContextPrepareStart, Execution: &projectionID, ContextOperation: agentgo.ContextProject})
		req, err := r.project(callCtx, r.state.Messages, r.materials)
		r.emit(agentgo.Event{Type: agentgo.EventContextPrepareEnd, Execution: &projectionID, ContextOperation: agentgo.ContextProject, Err: err})
		if err != nil {
			return zero, err
		}
		tokens := 0
		if window > 0 {
			tokens, err = agentgo.EstimateRequestTokens(req)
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
					return zero, fmt.Errorf("%w: input=%d window=%d after compaction", agentgo.ErrContextBudgetExceeded, tokens, window)
				}
				compressed = true
				result := r.compact(ctx, tokens, agentgo.ContextCompact)()
				if err := r.apply(result); err != nil {
					return zero, err
				}
				if !result.candidate.Changed {
					return zero, fmt.Errorf("%w: input=%d window=%d", agentgo.ErrContextBudgetExceeded, tokens, window)
				}
				continue
			}
			if tokens >= r.contextManager.compactAt && r.background == nil {
				job := r.compact(r.ctx, tokens, agentgo.ContextBackgroundCompact)
				ch := make(chan compactResult, 1)
				r.background = ch
				go func() { ch <- job() }()
			}
		}
		result, err := r.executor.Call(callCtx, r.model, agentgo.ModelExecution{Execution: coord, Request: req, Artifacts: r.materials})
		if err == nil || window == 0 || !agentgo.IsContextOverflow(err) || coord.Attempt > 1 {
			return result, err
		}
		if r.background != nil {
			<-r.background
			r.background = nil
		}
		change := r.compact(ctx, tokens, agentgo.ContextRecoverOverflow)()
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
