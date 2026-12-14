// Package msg contains CCR's concrete review-domain AgentMessages. Each type
// owns its raw form, compaction policy, priority, and model projection; Harness
// projects these values at the provider boundary; request-local ToolView values retain the original
// AgentMessage while changing only its displayed representation.
package msg

import (
	"maps"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/llm"
)

type messageMeta struct {
	timestamp time.Time
}

func newMessageMeta() messageMeta { return messageMeta{timestamp: time.Now()} }

func (m messageMeta) GetTimestamp() time.Time { return m.timestamp }

// Text creates a generic model-level message. Steering prompts have no CCR
// domain lifecycle, so chat.Message is their native representation.
func Text(role, content string) chat.AgentMessage {
	return chat.Message{Role: chat.Role(role), Content: []chat.ContentBlock{chat.TextBlock(content)}, Timestamp: time.Now()}
}

// Wrap boxes native messages as AgentMessages without changing their contents.
func Wrap(messages []chat.Message) []chat.AgentMessage {
	out := make([]chat.AgentMessage, len(messages))
	for i, m := range messages {
		out[i] = m
	}
	return out
}

func domainRole(message chat.Message) chat.Role    { return message.Role }
func domainText(message chat.Message) string       { return message.TextContent() }
func domainHasToolCalls(message chat.Message) bool { return len(message.ToolCalls()) > 0 }
func domainToMessage(message chat.Message, toolName string, timestamp time.Time) (chat.Message, bool) {
	message.Timestamp = timestamp
	if toolName != "" {
		message.Metadata = maps.Clone(message.Metadata)
		if message.Metadata == nil {
			message.Metadata = map[string]any{}
		}
		message.Metadata["tool_name"] = toolName
	}
	return message, true
}

// compactRepresentation selects the first message-owned representation that
// satisfies expect. Representation types stay private to each message; this
// helper only centralizes ratio accounting.
func compactRepresentation[R ~uint8](expect float64, current, maxRepresentation R, render func(R) chat.Message) (R, float64) {
	var rawRepresentation R
	raw := render(rawRepresentation)
	rawTokens := llm.CountTokens(raw.TextContent())
	if rawTokens <= 0 {
		return current, 1
	}
	ratio := func(representation R) float64 {
		wire := render(representation)
		return float64(llm.CountTokens(wire.TextContent())) / float64(rawTokens)
	}
	actual := ratio(current)
	if actual <= expect {
		return current, actual
	}
	for representation := current + 1; representation <= maxRepresentation; representation++ {
		current = representation
		actual = ratio(representation)
		if actual <= expect {
			break
		}
	}
	return current, actual
}
