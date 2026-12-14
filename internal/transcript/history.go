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

// An interrupted execution can leave a tool proposal with no recorded result.
// Do not submit an unpaired proposal or a detached receipt to a provider.
func RepairMessageSequence(history []Message) []Message {
	out := make([]Message, 0, len(history))
	for i, m := range history {
		if m.Role == RoleTool {
			continue
		}
		if !m.HasToolCalls() {
			out = append(out, m)
			continue
		}
		replies := map[string]Message{}
		for _, r := range history[i+1:] {
			if r.Role != RoleTool {
				break
			}
			id, _ := r.Metadata["tool_call_id"].(string)
			replies[id] = r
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
		out = append(out, m)
		for _, c := range m.ToolCalls() {
			out = append(out, replies[c.ID])
		}
	}
	return out
}
