package transcript

import (
	"context"
	"time"

	"github.com/Pi-in-Go/PiG/ai"
)

type ExecutionKind string

const (
	ExecutionKindModel   ExecutionKind = "model"
	ExecutionKindTool    ExecutionKind = "tool"
	ExecutionKindCompact ExecutionKind = "compact"
)

type StreamEventType string

const (
	StreamEventTextDelta StreamEventType = "text_delta"
	StreamEventDone      StreamEventType = "done"
	StreamEventError     StreamEventType = "error"
)

type LLMRequest struct {
	Messages []Message   `json:"messages"`
	Tools    []ToolSpec  `json:"tools,omitempty"`
	Config   *CallConfig `json:"config,omitempty"`
}

type CallConfig struct {
	Temperature    *float64
	ThinkingLevel  ThinkingLevel
	ThinkingBudget int
	APIKey         string `json:"-"`
	SessionID      string
	PromptCacheKey string
	MaxTokens      int
	ToolChoice     any
	ResponseFormat *ResponseFormat
}

type ResponseFormat struct {
	Type string `json:"type"`
}

type ChatModel interface {
	Generate(ctx context.Context, messages []Message, tools []ToolSpec, opts ...CallOption) (*LLMResponse, error)
	GenerateStream(ctx context.Context, messages []Message, tools []ToolSpec, opts ...CallOption) (<-chan StreamEvent, error)
	SupportsTools() bool
}

type StreamEvent struct {
	// Native stays on the live stream. Recording uses the typed Message.
	Native ai.AssistantMessageEvent `json:"-"`
	Type   StreamEventType

	Delta   string
	Message Message

	StopReason StopReason
	Err        error
}

type ModelAttempt struct {
	Index        int           `json:"index"`
	Endpoint     string        `json:"endpoint"`
	Model        string        `json:"model,omitempty"`
	Duration     time.Duration `json:"duration_ns,omitempty"`
	TimeoutScope string        `json:"timeout_scope,omitempty"`
	ErrorKind    string        `json:"error_kind,omitempty"`
	WillFailover bool          `json:"will_failover,omitempty"`
	Published    bool          `json:"published,omitempty"`
	Usage        *Usage        `json:"usage,omitempty"`
}

type ModelCallSettings struct {
	ThinkingLevel  ThinkingLevel `json:"thinking_level,omitempty"`
	ThinkingBudget int           `json:"thinking_budget,omitempty"`
	MaxTokens      int           `json:"max_tokens,omitempty"`
}

type ModelExecution struct {
	Artifacts ArtifactManager
	Execution
	Request LLMRequest
	// Only the conversation publishes into the running agent.
	OnStream func(ai.AssistantMessageEvent) error `json:"-"`
}

type ModelResult struct {
	Message Message
}

type ModelExecutorConfig struct {
	Middlewares []ModelMiddleware
	OnEvent     func(Event)
}

type Execution struct {
	ID        string
	Kind      ExecutionKind
	ParentID  string
	TurnIndex int
	Attempt   int
}

type ToolExecution struct {
	Artifacts ArtifactManager
	Execution
	Call ToolCall
}
