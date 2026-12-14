package harness

import (
	"context"
	"encoding/json"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/recording"
)

// ToolRequest adds review scope and endpoint identity to a native tool call.
type ToolRequest struct {
	Scope recording.Scope
	Tool  tool.Tool
	Call  chat.ToolCall

	Args  map[string]any
	Alias string
}

// ToolHandler lets a domain extension handle a tool without teaching the
// execution kernel its argument or result semantics.
type ToolHandler interface {
	HandleTool(context.Context, ToolRequest) (tool.TaskCheckpoint, bool)
}

// TurnContextProvider supplies incremental context at model-turn boundaries.
// The provider owns the source semantics (for example, a Review Team board);
// Harness only commits the returned typed messages into the conversation.
type TurnContextProvider interface {
	PullTurnContext(context.Context, recording.Scope) []chat.AgentMessage
}

type ExecutionEventType string

const (
	EventModelResponse    ExecutionEventType = "model_response"
	EventToolStart        ExecutionEventType = "tool_start"
	EventToolEnd          ExecutionEventType = "tool_end"
	EventContextCompacted ExecutionEventType = "context_compacted"
	EventExecutionEnd     ExecutionEventType = "execution_end"
	EventExecutionError   ExecutionEventType = "execution_error"
)

// ExecutionEvent is the review-facing event stream exposed by Harness.
// Model facts retain transcript types; review scope and UI routing stay here.
type ExecutionEvent struct {
	Type    ExecutionEventType
	Message *chat.Message

	Usage *chat.Usage

	ToolCallID string
	Tool       string
	Arguments  json.RawMessage
	Result     json.RawMessage
	IsError    bool
	Alias      string
	Model      string
	Duration   time.Duration
	EndReason  string
	Compaction *recording.ContextCompaction
	Err        error
}

// EventSink receives ordered execution events synchronously.
type EventSink interface {
	OnExecutionEvent(ExecutionEvent)
}

type EventSinkFunc func(ExecutionEvent)

func (f EventSinkFunc) OnExecutionEvent(event ExecutionEvent) { f(event) }

// Warning describes a non-fatal warning recorded around an execution.
type Warning struct {
	File    string `json:"file"`
	Message string `json:"message"`
	Type    string `json:"type"`
}
