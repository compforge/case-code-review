package transcript

import (
	"encoding/json"
	"time"
)

type EventType string

const (
	EventModelAttempt        EventType = "model_attempt"
	EventAgentStart          EventType = "agent_start"
	EventAgentEnd            EventType = "agent_end"
	EventTurnStart           EventType = "turn_start"
	EventTurnEnd             EventType = "turn_end"
	EventModelExecStart      EventType = "model_exec_start"
	EventModelExecEnd        EventType = "model_exec_end"
	EventModelRequest        EventType = "model_request"
	EventModelStream         EventType = "model_stream"
	EventModelResponse       EventType = "model_response"
	EventMessageEnd          EventType = "message_end"
	EventToolQueued          EventType = "tool_queued"
	EventToolInvokeStart     EventType = "tool_invoke_start"
	EventToolInvokeEnd       EventType = "tool_invoke_end"
	EventToolExecStart       EventType = "tool_exec_start"
	EventToolExecEnd         EventType = "tool_exec_end"
	EventContextProjected    EventType = "context_projected"
	EventContextCompacted    EventType = "context_compacted"
	EventContextPrepareStart EventType = "context_prepare_start"
	EventContextPrepareEnd   EventType = "context_prepare_end"
	EventRetryWaitStart      EventType = "retry_wait_start"
	EventRetryWaitEnd        EventType = "retry_wait_end"
	EventError               EventType = "error"
)

type EndReason string

const (
	EndReasonStop     EndReason = "stop"
	EndReasonLength   EndReason = "length"
	EndReasonMaxTurns EndReason = "max_turns"
	EndReasonAborted  EndReason = "aborted"
	EndReasonError    EndReason = "error"
)

type ContextOperation string

const (
	ContextCompact           ContextOperation = "compact"
	ContextProject           ContextOperation = "project"
	ContextRecoverOverflow   ContextOperation = "recover_overflow"
	ContextBackgroundCompact ContextOperation = "background_compact"
)

type RunSummary struct {
	TurnCount        int
	ToolCalls        int
	ToolErrors       int
	EndReason        EndReason
	LengthRecoveries int
}

type LengthRecoveryInfo struct {
	Count       int
	Limit       int
	WillRecover bool
}

type Event struct {
	ModelStream      *StreamEvent
	Type             EventType
	Timestamp        time.Time
	TurnIndex        int
	ContextOperation ContextOperation
	Execution        *Execution
	ModelRequest     *LLMRequest
	ToolResult       *ToolResult
	Message          AgentMessage

	ToolID string
	Tool   string

	Args    json.RawMessage
	Result  json.RawMessage
	IsError bool

	Err            error
	ContextItems   []ContextItem
	Compaction     *CompactionInfo
	Summary        *RunSummary
	ModelCall      *ModelCallSettings
	ModelAttempt   *ModelAttempt
	LengthRecovery *LengthRecoveryInfo
	State          *AgentState
}

type RunProgress struct {
	EndReason        EndReason
	Active           bool
	CompletedTurns   int
	LengthRecoveries int
	ToolCalls        int
	ToolErrors       int
}

type AgentState struct {
	Messages   []AgentMessage `codec:"messages"`
	Artifacts  []Artifact     `codec:"artifacts"`
	Tools      []Tool
	TotalUsage Usage       `codec:"totalusage"`
	Progress   RunProgress `codec:"progress"`
}

type AgentSnapshot struct {
	State AgentState `codec:"state"`
}

type AgentContext struct{ Messages []AgentMessage }
type BeforeTurnContext struct {
	Context   AgentContext
	TurnIndex int
}
type StopInfo struct{ Trigger string }

const (
	StopTriggerEndTurn   = "end"
	StopTriggerAfterTool = "tool"
)

type StopDecision struct {
	Allow         bool
	InjectMessage string
}
