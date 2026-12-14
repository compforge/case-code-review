package harness

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"path/filepath"

	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/recording/operation"
	agentsession "github.com/qiankunli/case-code-review/internal/session"
	"github.com/qiankunli/case-code-review/internal/telemetry"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// executionOperations translates runtime facts at the Harness boundary. Middleware
// only propagates stage identity into actual calls; Event timestamps own timing.
// The loop consumer and the background model observer share the stage index.
type executionOperations struct {
	mu       sync.Mutex
	run      *agentsession.Run
	ctx      context.Context
	reviewID string
	id       string
	runID    string
	started  time.Time
	root     operation.Handle
	stages   map[operation.ID]operation.Handle
	parents  map[string]operation.ID
}

func (e *Execution) beginOperations(ctx context.Context, started time.Time) (context.Context, *executionOperations) {
	ctx = e.spec.Session.Context(ctx)
	ref, ok := operation.FromContext(ctx)
	if !ok || ref.ReviewID == "" {
		return ctx, nil
	}
	ctx, root := telemetry.BeginOperation(ctx, "execution", operation.WithParent(ref.OperationID), operation.WithID(operation.ID(e.id)), operation.WithStartTime(started), operation.WithAttributes(
		operation.Attribute{Key: "context_reused", Value: e.spec.LoopSession.HasContext()}, operation.Attribute{Key: "session_file", Value: filepath.Base(e.sessionPath)}, operation.Attribute{Key: "session_id", Value: e.sessionID()}, operation.Attribute{Key: "execution_id", Value: e.id}, operation.Attribute{Key: "scope_id", Value: e.spec.Scope.ID}, operation.Attribute{Key: "task_type", Value: e.recorder.taskType}, operation.Attribute{Key: "kind", Value: e.spec.Scope.Kind}, operation.Attribute{Key: "scope", Value: e.spec.Scope.Type}, operation.Attribute{Key: "paths", Value: e.spec.Scope.Paths}, operation.Attribute{Key: "filePath", Value: e.spec.Scope.Path()}))
	return ctx, &executionOperations{ctx: ctx, reviewID: ref.ReviewID, id: e.id, runID: e.id, started: started, root: root, stages: map[operation.ID]operation.Handle{}, parents: map[string]operation.ID{}}
}

func (r *executionOperations) coordinate(kind string, e chat.Execution) operation.ID {
	return executionOperationID(r.runID, kind, e)
}
func (r *executionOperations) turn(index int) operation.ID {
	return operation.ID(fmt.Sprintf("%s/turn/%d", r.runID, index))
}
func (r *executionOperations) bind(ctx context.Context, kind string, e chat.Execution) context.Context {
	if r == nil {
		return ctx
	}
	return operation.NewContext(ctx, operation.Ref{ReviewID: r.reviewID, OperationID: r.coordinate(kind, e)})
}
func (r *executionOperations) model(ctx context.Context, e chat.ModelExecution, next chat.ModelExecuteFunc) (chat.LLMResponse, error) {
	return next(r.bind(ctx, "model", e.Execution), e)
}
func (r *executionOperations) tool(ctx context.Context, e chat.ToolExecution, next chat.ToolExecuteFunc) (chat.ToolResult, error) {
	return next(r.bind(ctx, "tool", e.Execution), e)
}

func (r *executionOperations) observe(ev chat.Event) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var id, parent operation.ID
	var name string
	var begin bool
	attributes := []operation.Attribute{{Key: "execution_id", Value: r.id}}
	if ev.Execution != nil {
		e := *ev.Execution
		if e.Kind == chat.ExecutionKindCompact || (e.Kind == chat.ExecutionKindModel && e.ParentID != "") {
			attributes = append(attributes, operation.Attribute{Key: "task_type", Value: recording.MemoryCompressionTask})
		}
		if r.run != nil {
			attributes = append(attributes, operation.Attribute{Key: "session_ref", Value: r.run.Ref(e)})
		}
		parent = r.turn(e.TurnIndex)
		if e.ParentID != "" {
			if p, ok := r.parents[e.ParentID]; ok {
				parent = p
			}
		}
		attributes = append(attributes, operation.Attribute{Key: "agent_execution_id", Value: e.ID}, operation.Attribute{Key: "attempt", Value: e.Attempt}, operation.Attribute{Key: "turn", Value: e.TurnIndex})
		switch ev.Type {
		case chat.EventModelExecStart, chat.EventModelExecEnd:
			id, name, begin = r.coordinate("model", e), "model.attempt", ev.Type == chat.EventModelExecStart
		case chat.EventContextPrepareStart, chat.EventContextPrepareEnd:
			name = "context." + string(ev.ContextOperation)
			id, begin = r.coordinate(name, e), ev.Type == chat.EventContextPrepareStart
		case chat.EventRetryWaitStart, chat.EventRetryWaitEnd:
			id, name, begin = r.coordinate("retry", e), "retry.wait", ev.Type == chat.EventRetryWaitStart
		case chat.EventToolQueued:
			id, name, begin = r.coordinate("queue", e), "tool.queue", true
		case chat.EventToolExecStart, chat.EventToolExecEnd:
			if ev.Type == chat.EventToolExecStart {
				r.end(r.coordinate("queue", e), ev)
			}
			id, name, begin = r.coordinate("tool", e), "tool.execution", ev.Type == chat.EventToolExecStart
		case chat.EventToolInvokeStart, chat.EventToolInvokeEnd:
			id, name, begin = r.coordinate("invoke", e), "tool.invoke", ev.Type == chat.EventToolInvokeStart
			parent = r.coordinate("tool", e)
		default:
			return
		}
		if begin && (ev.Type == chat.EventModelExecStart || (ev.Type == chat.EventContextPrepareStart && ev.ContextOperation != chat.ContextProject) || ev.Type == chat.EventToolExecStart) {
			r.parents[e.ID] = id
		}
		if ev.Tool != "" {
			attributes = append(attributes, operation.Attribute{Key: "tool", Value: ev.Tool})
		}
	} else if ev.Type == chat.EventTurnStart || ev.Type == chat.EventTurnEnd {
		id, parent, name, begin = r.turn(ev.TurnIndex), r.root.ID(), "turn", ev.Type == chat.EventTurnStart
		attributes = append(attributes, operation.Attribute{Key: "turn", Value: ev.TurnIndex})
	} else {
		return
	}
	if begin {
		stage, err := operation.Begin(r.reviewID, name, operation.WithID(id), operation.WithParent(parent), operation.WithStartTime(ev.Timestamp), operation.WithAttributes(attributes...))
		if err != nil {
			telemetry.ReportRecordingError(err)
			return
		}
		r.stages[id] = stage
	} else {
		r.end(id, ev)
	}
}

func (r *executionOperations) end(id operation.ID, ev chat.Event) {
	if stage, ok := r.stages[id]; ok {
		err := ev.Err
		if err == nil && ev.IsError {
			err = errors.New("tool returned an error result")
		}
		telemetry.ReportRecordingError(stage.End(err, operation.WithEndTime(ev.Timestamp), operation.WithEndAttributes(operation.Attribute{Key: "failure", Value: llm.DescribeError(ev.Err)})))
		delete(r.stages, id)
	}
	// Missing starts/ends remain missing evidence; do not invent successful work.
}
func (r *executionOperations) finish(result ExecutionResult, err error) {
	if r == nil {
		return
	}
	if err == nil && r.ctx.Err() != nil {
		err = r.ctx.Err()
	}
	if err == nil && result.State != OutcomeCompleted {
		err = fmt.Errorf("%s: %s", result.State, result.Reason)
	}
	options := []operation.EndOption{}
	if !r.started.IsZero() && result.Duration > 0 {
		options = append(options, operation.WithEndTime(r.started.Add(result.Duration)))
	}
	options = append(options, operation.WithEndAttributes(operation.Attribute{Key: "outcome", Value: result.State}, operation.Attribute{Key: "reason", Value: result.Reason}, operation.Attribute{Key: "turns", Value: result.Turns}, operation.Attribute{Key: "tool_calls", Value: result.ToolCalls}, operation.Attribute{Key: "tool_errors", Value: result.ToolErrors}, operation.Attribute{Key: "incomplete_stages", Value: len(r.stages)}))
	telemetry.EndOperation(r.ctx, r.root, err, options...)
}

func executionOperationID(executionID, kind string, e chat.Execution) operation.ID {
	return operation.ID(fmt.Sprintf("%s/%s/%s/%d", executionID, kind, e.ID, e.Attempt))
}

func (e *Execution) sessionID() string {
	if e.localSession != nil {
		return e.localSession.ID()
	}
	return ""
}
