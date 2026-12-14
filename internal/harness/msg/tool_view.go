package msg

import (
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// ToolView is a request-local representation. Its original message retains raw
// evidence even when the displayed text is bounded or deduplicated.
type ToolView struct {
	chat.AgentMessage
	content string
}

func (v *ToolView) Raw() chat.AgentMessage  { return v.AgentMessage.Raw() }
func (v *ToolView) TextContent() string     { return v.content }
func (v *ToolView) ThinkingContent() string { return "" }
func (v *ToolView) ToMessage() (chat.Message, bool) {
	m, include := v.AgentMessage.ToMessage()
	m.Content = []chat.ContentBlock{chat.TextBlock(v.content)}
	return m, include
}
func (v *ToolView) ToolName() string {
	if named, ok := v.AgentMessage.(interface{ ToolName() string }); ok {
		return named.ToolName()
	}
	return ""
}

// A clipped range must not advertise full source through ContextItems or the
// harness's typed-file visibility checks. It remains available through Raw.
func (v *ToolView) ContextItems() []chat.ContextItem { return nil }

func limitToolMessage(message chat.AgentMessage) chat.AgentMessage {
	if message == nil || message.GetRole() != chat.RoleTool {
		return message
	}
	if len(message.TextContent()) <= tool.MaxResultBytes {
		return message
	}
	return &ToolView{AgentMessage: message, content: tool.LimitResult(message.TextContent(), tool.MaxResultBytes)}
}

func LimitToolMessages(messages []chat.AgentMessage) []chat.AgentMessage {
	out := append([]chat.AgentMessage(nil), messages...)
	for i, message := range out {
		out[i] = limitToolMessage(message)
	}
	return out
}
