package harness

import (
	"context"
	"encoding/json"
	"fmt"

	pi "github.com/Pi-in-Go/PiG/agent"
	"github.com/Pi-in-Go/PiG/ai"
	"github.com/compforge/agentgo"
)

type piTool struct {
	agentgo.Tool
	run *piRun
}

func (t piTool) Label() string { return t.Name() }
func (t piTool) Schema() ai.ToolSchema {
	return ai.ToolSchema{Name: t.Name(), Description: t.Description(), Parameters: t.Tool.Schema()}
}
func (t piTool) ExecutionMode() pi.ToolExecutionMode { return pi.ToolModeSequential }

func (r *piRun) toolID(id, parent string) agentgo.Execution {
	return agentgo.Execution{ID: fmt.Sprintf("tool-%d-%s", r.call.TurnIndex, id), Kind: agentgo.ExecutionKindTool, Attempt: 1, TurnIndex: r.call.TurnIndex, ParentID: parent}
}

func toolResult(id, name, text string, failed bool) agentgo.ToolResult {
	return agentgo.ToolResult{ToolCallID: id, ToolName: name, Content: json.RawMessage(text), IsError: failed}
}

func (r *piRun) onPiEvent(event pi.AgentEvent) error {
	switch ev := event.(type) {
	case pi.AgentStartEvent:
		r.emit(agentgo.Event{Type: agentgo.EventAgentStart})
	case pi.TurnStartEvent:
		r.emit(agentgo.Event{Type: agentgo.EventTurnStart, TurnIndex: r.summary.TurnCount + 1, Timestamp: ev.Timestamp})
	case pi.MessageEndEvent:
		if messages, ok := ev.Message.Custom["messages"].([]agentgo.AgentMessage); ok {
			r.commit(messages...)
		}
	case pi.ToolExecutionStartEvent:
		r.startTool(r.toolID(ev.ToolCallID, ""), agentgo.ToolCall{ID: ev.ToolCallID, Name: ev.ToolName, Args: ev.Args})
	case pi.ToolExecutionEndEvent:
		r.endTool(r.toolID(ev.ToolCallID, ""), toolResult(ev.ToolCallID, ev.ToolName, ev.Result.Text(), ev.IsError))
	}
	return nil
}

func (r *piRun) startTool(id agentgo.Execution, call agentgo.ToolCall) {
	ev := agentgo.Event{Type: agentgo.EventToolQueued, Execution: &id, ToolID: call.ID, Tool: call.Name, Args: call.Args}
	r.emit(ev)
	ev.Type = agentgo.EventToolExecStart
	r.emit(ev)
}

func (r *piRun) endTool(id agentgo.Execution, result agentgo.ToolResult) {
	r.emit(agentgo.Event{Type: agentgo.EventToolExecEnd, Execution: &id, ToolID: result.ToolCallID, Tool: result.ToolName, ToolResult: &result, Result: result.Content, IsError: result.IsError})
}

func (t piTool) Execute(ctx context.Context, id string, params json.RawMessage, _ pi.ToolUpdateCallback) (pi.AgentToolResult, error) {
	r := t.run
	call := agentgo.ToolCall{ID: id, Name: t.Name(), Args: params}
	result, err := r.invoke(ctx, t.Tool, agentgo.ToolExecution{Execution: r.toolID(id, ""), Call: call})
	if err != nil {
		return pi.AgentToolResult{}, err
	}
	return pi.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: string(result.Content)}}, IsError: result.IsError}, nil
}

func (r *piRun) invoke(ctx context.Context, t agentgo.Tool, execution agentgo.ToolExecution) (agentgo.ToolResult, error) {
	execution.Artifacts = r.materials
	ctx = agentgo.ContextWithExecution(ctx, execution.Execution)
	return r.timing.tool(ctx, execution, func(ctx context.Context, ex agentgo.ToolExecution) (agentgo.ToolResult, error) {
		return r.toolMiddleware()(ctx, ex, func(ctx context.Context, ex agentgo.ToolExecution) (agentgo.ToolResult, error) {
			ev := agentgo.Event{Type: agentgo.EventToolInvokeStart, Execution: &ex.Execution, ToolID: ex.Call.ID, Tool: ex.Call.Name}
			r.emit(ev)
			if _, ok := t.(*CodeMode); ok {
				ctx = context.WithValue(ctx, codeScopeKey{}, &codeScope{run: r, parent: ex.ID})
			}
			data, err := t.Execute(ctx, ex.Call.Args)
			ev.Type, ev.Err = agentgo.EventToolInvokeEnd, err
			r.emit(ev)
			return handledToolResult(ex.Call, data), err
		})
	})
}
