package transcript

import (
	"encoding/json"
	"unicode/utf8"

	"github.com/qiankunli/case-code-review/internal/transcript/codec"
)

func NewCodec(options ...codec.Option) (codec.Codec, error) {
	return codec.New(append([]codec.Option{codec.Type[Message]("ccr.message.v2"), codec.Type[AgentState]("ccr.state.v2"), codec.Type[AgentSnapshot]("ccr.checkpoint.v2")}, options...)...)
}

func EstimateTokens(m AgentMessage) int {
	projected, ok := m.ToMessage()
	if !ok {
		return 0
	}
	n := 0
	for _, b := range projected.Content {
		if b.Image != nil {
			n += 1200
		}
		s := b.Text + b.Thinking
		if c := b.ToolCall; c != nil {
			n += (len(c.Name) + len(c.Args) + 3) / 4
		}
		runes := utf8.RuneCountInString(s)
		if len(s) > 2*runes {
			n += (3*runes + 1) / 2
		} else {
			n += (len(s) + 3) / 4
		}
	}
	return max(1, n)
}
func EstimateRequestTokens(req LLMRequest) (int, error) {
	n := 0
	for _, m := range req.Messages {
		n += EstimateTokens(m)
	}
	if len(req.Tools) > 0 {
		raw, err := json.Marshal(req.Tools)
		if err != nil {
			return 0, err
		}
		n += (len(raw) + 3) / 4
	}
	return n, nil
}

// Projection keeps costs on messages, not individual items: one tool batch
// or navigation catalog may supply many items for a single token charge.
type Projection struct {
	Messages []Message
	Items    []ContextItem
	Costs    []MessageCost
}
type MessageCost struct {
	Role            Role   `json:"role"`
	Kind            string `json:"kind"`
	EstimatedTokens int    `json:"estimated_tokens"`
}

func MaterialKind(m AgentMessage) string {
	if typed, ok := m.(interface{ MaterialKind() string }); ok {
		return typed.MaterialKind()
	}
	return string(m.GetRole())
}

// RenderProjection drops orphaned tool results and unmatched proposals before
// recording their identities. A reply follows its call even after reordering.
func RenderProjection(view []AgentMessage) Projection {
	var result Projection
	var origins []AgentMessage
	var history []Message
	for _, m := range view {
		if wire, ok := m.ToMessage(); ok {
			history = append(history, wire)
			origins = append(origins, m)
		}
	}
	emit := func(i int, wire Message) {
		origin := origins[i]
		result.Messages = append(result.Messages, wire)
		result.Costs = append(result.Costs, MessageCost{Role: wire.Role, Kind: MaterialKind(origin), EstimatedTokens: EstimateTokens(wire)})
		if p, ok := origin.(interface{ ContextItems() []ContextItem }); ok {
			for _, item := range p.ContextItems() {
				item.MessageNo = len(result.Messages)
				result.Items = append(result.Items, item)
			}
		}
	}
	for i, m := range history {
		if m.Role == RoleTool {
			continue
		}
		if !m.HasToolCalls() {
			emit(i, m)
			continue
		}
		replies := map[string]int{}
		for n, r := range history[i+1:] {
			if r.Role != RoleTool {
				break
			}
			id, _ := r.Metadata["tool_call_id"].(string)
			replies[id] = i + 1 + n
		}
		blocks := make([]ContentBlock, 0, len(m.Content))
		for _, b := range m.Content {
			if b.ToolCall != nil {
				if _, ok := replies[b.ToolCall.ID]; !ok {
					continue
				}
			}
			blocks = append(blocks, b)
		}
		if len(blocks) == 0 {
			continue
		}
		m.Content = blocks
		emit(i, m)
		for _, c := range m.ToolCalls() {
			j := replies[c.ID]
			emit(j, history[j])
		}
	}
	return result
}
