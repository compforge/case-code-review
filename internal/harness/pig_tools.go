package harness

import (
	"context"
	"encoding/json"
	"fmt"

	pi "github.com/Pi-in-Go/PiG/agent"
	"github.com/Pi-in-Go/PiG/ai"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

type piTool struct {
	chat.Tool
	run *piRun
}

func (t piTool) Label() string { return t.Name() }
func (t piTool) Schema() ai.ToolSchema {
	return ai.ToolSchema{Name: t.Name(), Description: t.Description(), Parameters: t.Tool.Schema()}
}
func (t piTool) ExecutionMode() pi.ToolExecutionMode { return pi.ToolModeSequential }

func (r *piRun) toolID(id, parent string) chat.Execution {
	return chat.Execution{ID: fmt.Sprintf("tool-%d-%s", r.call.TurnIndex, id), Kind: chat.ExecutionKindTool, Attempt: 1, TurnIndex: r.call.TurnIndex, ParentID: parent}
}

func toolResult(id, name, text string, failed bool) chat.ToolResult {
	return chat.ToolResult{ToolCallID: id, ToolName: name, Content: json.RawMessage(text), IsError: failed}
}

func (r *piRun) onPiEvent(event pi.AgentEvent) error {
	switch ev := event.(type) {
	case pi.AgentStartEvent:
		r.emit(chat.Event{Type: chat.EventAgentStart})
	case pi.TurnStartEvent:
		r.emit(chat.Event{Type: chat.EventTurnStart, TurnIndex: r.summary.TurnCount + 1, Timestamp: ev.Timestamp})
	case pi.MessageEndEvent:
		if messages, ok := ev.Message.Custom["messages"].([]chat.AgentMessage); ok {
			r.commit(messages...)
		}
	case pi.ToolExecutionStartEvent:
		r.startTool(r.toolID(ev.ToolCallID, ""), chat.ToolCall{ID: ev.ToolCallID, Name: ev.ToolName, Args: ev.Args})
	case pi.ToolExecutionEndEvent:
		r.endTool(r.toolID(ev.ToolCallID, ""), toolResult(ev.ToolCallID, ev.ToolName, ev.Result.Text(), ev.IsError))
	}
	return nil
}

func (r *piRun) startTool(id chat.Execution, call chat.ToolCall) {
	ev := chat.Event{Type: chat.EventToolQueued, Execution: &id, ToolID: call.ID, Tool: call.Name, Args: call.Args}
	r.emit(ev)
	ev.Type = chat.EventToolExecStart
	r.emit(ev)
}

func (r *piRun) endTool(id chat.Execution, result chat.ToolResult) {
	r.emit(chat.Event{Type: chat.EventToolExecEnd, Execution: &id, ToolID: result.ToolCallID, Tool: result.ToolName, ToolResult: &result, Result: result.Content, IsError: result.IsError})
}

func (t piTool) Execute(ctx context.Context, id string, params json.RawMessage, _ pi.ToolUpdateCallback) (pi.AgentToolResult, error) {
	r := t.run
	call := chat.ToolCall{ID: id, Name: t.Name(), Args: params}
	result, err := r.invoke(ctx, t.Tool, chat.ToolExecution{Execution: r.toolID(id, ""), Call: call})
	if err != nil {
		return pi.AgentToolResult{}, err
	}
	return pi.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: string(result.Content)}}, IsError: result.IsError}, nil
}

func (r *piRun) invoke(ctx context.Context, t chat.Tool, execution chat.ToolExecution) (chat.ToolResult, error) {
	execution.Artifacts = r.materials
	ctx = chat.ContextWithExecution(ctx, execution.Execution)
	return r.timing.tool(ctx, execution, func(ctx context.Context, ex chat.ToolExecution) (chat.ToolResult, error) {
		return r.toolMiddleware()(ctx, ex, func(ctx context.Context, ex chat.ToolExecution) (chat.ToolResult, error) {
			ev := chat.Event{Type: chat.EventToolInvokeStart, Execution: &ex.Execution, ToolID: ex.Call.ID, Tool: ex.Call.Name}
			r.emit(ev)
			if _, ok := t.(*CodeMode); ok {
				ctx = context.WithValue(ctx, codeScopeKey{}, &codeScope{run: r, parent: ex.ID})
			}
			data, err := t.Execute(ctx, ex.Call.Args)
			ev.Type, ev.Err = chat.EventToolInvokeEnd, err
			r.emit(ev)
			return handledToolResult(ex.Call, data), err
		})
	})
}
