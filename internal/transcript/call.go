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

type LLMRequest struct {
	// PiMessages is the live PiG request after projection. Messages retains
	// provider state for routing and is the only journal representation.
	PiMessages []ai.Message `json:"-"`
	Messages   []Message    `json:"messages"`
	Tools      []ToolSpec   `json:"tools,omitempty"`
	Config     *CallConfig  `json:"config,omitempty"`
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

// ModelProgress receives PiG's non-terminal events synchronously. A nil
// receiver still drains the provider and accounts for the entire response.
type ModelProgress func(ai.AssistantMessageEvent) error

// ChatModel returns one outcome, including any partial response on error.
// Implementations must finish progress and attempt reporting before returning.
type ChatModel interface {
	Generate(ctx context.Context, request LLMRequest, progress ModelProgress) (*LLMResponse, error)
}

type LLMResponse struct {
	Message Message
	// Only live agent calls need the provider's terminal event.
	Terminal ai.AssistantMessageEvent `json:"-"`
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
	OnProgress ModelProgress `json:"-"`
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
