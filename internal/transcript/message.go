// Package transcript describes CCR review messages, evidence and provider calls.
// PiG owns the agent loop. These records survive a turn or a Lane handoff.
package transcript

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system"
	RoleTool      Role = "tool"
)

type StopReason string

const (
	StopReasonStop    StopReason = "stop"
	StopReasonLength  StopReason = "length"
	StopReasonToolUse StopReason = "toolUse"
	StopReasonError   StopReason = "error"
	StopReasonSafety  StopReason = "safety"
	StopReasonAborted StopReason = "aborted"
)

type ThinkingLevel string

const (
	ThinkingLow    ThinkingLevel = "low"
	ThinkingMedium ThinkingLevel = "medium"
)

type ProviderState struct {
	Provider string          `json:"provider"`
	Model    string          `json:"model,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

type Message struct {
	Role       Role           `json:"role"`
	Content    []ContentBlock `json:"content"`
	StopReason StopReason     `json:"stop_reason,omitempty"`
	Usage      *Usage         `json:"usage,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Timestamp  time.Time      `json:"timestamp"`
}

type ImageData struct {
	URL  string `json:"url,omitempty"`
	MIME string `json:"mime_type,omitempty"`
	Data []byte `json:"data,omitempty"`
}

type ContentBlock struct {
	Image         *ImageData     `json:"image,omitempty"`
	ProviderState *ProviderState `json:"provider_state,omitempty"`
	Type          string         `json:"type"`
	Text          string         `json:"text,omitempty"`
	Thinking      string         `json:"thinking,omitempty"`
	ToolCall      *ToolCall      `json:"tool_call,omitempty"`
	ToolName      string         `json:"tool_name,omitempty"`
}

// Usage keeps PiG's disjoint input counters. Reasoning is part of Output.
// +spec=Cache reads and writes contribute exactly once to prompt size, regardless of provider or cache hit rate.
// +link=component://docs/harness.md
type Usage struct {
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	Input       int    `json:"input"`
	Output      int    `json:"output"`
	Reasoning   int    `json:"reasoning,omitempty"`
	CacheRead   int    `json:"cache_read"`
	CacheWrite  int    `json:"cache_write"`
	TotalTokens int    `json:"total_tokens"`
}

func (u Usage) PromptTokens() int {
	return u.Input + u.CacheRead + u.CacheWrite
}

// Earlier v2 sessions included cache reads in input. The explicit prompt total
// distinguishes split counters, even for a prompt served entirely from cache.
type usageFields Usage
type recordedUsage struct {
	usageFields
	PromptTokens *int `json:"prompt_tokens"`
}

func (u Usage) MarshalJSON() ([]byte, error) {
	prompt := u.PromptTokens()
	return json.Marshal(recordedUsage{usageFields: usageFields(u), PromptTokens: &prompt})
}

func (u *Usage) UnmarshalJSON(data []byte) error {
	var record recordedUsage
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	*u = Usage(record.usageFields)
	if record.PromptTokens == nil {
		u.Input -= u.CacheRead
	}
	return nil
}

type AgentMessage interface {
	GetRole() Role
	GetTimestamp() time.Time
	Raw() AgentMessage
	TextContent() string
	ThinkingContent() string
	HasToolCalls() bool
	ToMessage() (message Message, include bool)
}

type ToolCall struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Args           json.RawMessage `json:"args"`
	ArgsInvalid    bool            `json:"args_invalid,omitempty"`
	ArgsRawText    string          `json:"args_raw_text,omitempty"`
	ArgsParseError string          `json:"args_parse_error,omitempty"`
}

type ToolResult struct {
	ToolCallID string          `json:"tool_call_id"`
	ToolName   string          `json:"-"`
	Content    json.RawMessage `json:"content,omitempty"`

	IsError bool `json:"is_error,omitempty"`
	Details any  `json:"details,omitempty"`
}

type Tool interface {
	Name() string
	Description() string
	Schema() map[string]any
	Execute(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

type ToolSpec struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Parameters   any    `json:"parameters"`
	DeferLoading bool   `json:"defer_loading,omitempty"`
	Strict       *bool  `json:"strict,omitempty"`
}

func TextBlock(s string) ContentBlock       { return ContentBlock{Type: "text", Text: s} }
func ThinkingBlock(s string) ContentBlock   { return ContentBlock{Type: "thinking", Thinking: s} }
func ToolCallBlock(t ToolCall) ContentBlock { return ContentBlock{Type: "toolCall", ToolCall: &t} }
func UserMsg(s string) Message {
	return Message{Role: RoleUser, Content: []ContentBlock{TextBlock(s)}, Timestamp: time.Now()}
}
func SystemMsg(s string) Message { m := UserMsg(s); m.Role = RoleSystem; return m }
func ToolResultMsg(id string, b json.RawMessage, failed bool) Message {
	var s string
	if json.Unmarshal(b, &s) != nil {
		s = string(b)
	}
	return Message{Role: RoleTool, Content: []ContentBlock{TextBlock(s)}, Timestamp: time.Now(), Metadata: map[string]any{"tool_call_id": id, "is_error": failed}}
}
func (m Message) Raw() AgentMessage          { return m }
func (m Message) GetRole() Role              { return m.Role }
func (m Message) GetTimestamp() time.Time    { return m.Timestamp }
func (m Message) ToMessage() (Message, bool) { return m, true }
func (m Message) TextContent() string {
	var b strings.Builder
	for _, part := range m.Content {
		b.WriteString(part.Text)
	}
	return b.String()
}
func (m Message) ThinkingContent() string {
	var b strings.Builder
	for _, part := range m.Content {
		b.WriteString(part.Thinking)
	}
	return b.String()
}
func (m Message) ToolCalls() []ToolCall {
	var calls []ToolCall
	for _, part := range m.Content {
		if part.ToolCall != nil {
			calls = append(calls, *part.ToolCall)
		}
	}
	return calls
}
func (m Message) HasToolCalls() bool {
	for _, b := range m.Content {
		if b.ToolCall != nil {
			return true
		}
	}
	return false
}
func ToMessages(history []AgentMessage) []Message {
	out := make([]Message, 0, len(history))
	for _, item := range history {
		if m, ok := item.ToMessage(); ok {
			out = append(out, m)
		}
	}
	return out
}
func (u *Usage) Add(part *Usage) {
	if part == nil {
		return
	}
	u.Input += part.Input
	u.Output += part.Output
	u.CacheRead += part.CacheRead
	u.CacheWrite += part.CacheWrite
	u.TotalTokens += part.TotalTokens
	u.Reasoning += part.Reasoning
}
func NormalizeThinkingLevel(level ThinkingLevel) ThinkingLevel {
	level = ThinkingLevel(strings.ToLower(strings.TrimSpace(string(level))))
	switch level {
	case "none":
		return "off"
	case "auto":
		return ""
	}
	return level
}
