package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Pi-in-Go/PiG/ai"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

type replayState struct {
	Signature string `json:"signature,omitempty"`
	Redacted  bool   `json:"redacted,omitempty"`
}

// +spec=`Provider signatures belong to one endpoint and requested model, including when the server returns a different model alias.`
func (e *endpoint) replay(m chat.Message) (ai.AssistantMessage, error) {
	a := ai.AssistantMessage{API: e.api, Provider: e.provider.ID(), Model: e.cfg.Model, StopReason: ai.StopReason(m.StopReason)}
	for _, b := range m.Content {
		var state replayState
		s := b.ProviderState
		if s != nil && (s.Provider != a.Provider || s.Model != a.Model) {
			if b.Type == "thinking" {
				continue
			}
			s = nil
		}
		if s != nil && len(s.Data) > 0 {
			if err := json.Unmarshal(s.Data, &state); err != nil {
				return a, err
			}
		}
		switch b.Type {
		case "thinking":
			a.Content = append(a.Content, ai.ThinkingContent{Thinking: b.Thinking, ThinkingSignature: state.Signature, Redacted: state.Redacted})
		case "toolCall":
			if b.ToolCall == nil {
				return a, fmt.Errorf("missing tool call")
			}
			call := b.ToolCall
			var args ai.JsonObject
			if !call.ArgsInvalid && len(call.Args) > 0 {
				if err := json.Unmarshal(call.Args, &args); err != nil {
					return a, err
				}
			}
			if args == nil {
				args = ai.JsonObject{}
			}
			a.Content = append(a.Content, ai.ToolCall{ID: call.ID, Name: call.Name, Arguments: args, ThoughtSignature: state.Signature})
		default:
			a.Content = append(a.Content, ai.TextContent{Text: b.Text, TextSignature: state.Signature})
		}
	}
	return a, nil
}

func (e *endpoint) providerMessage(r *ai.AssistantMessage, arguments map[int]json.RawMessage) (chat.Message, error) {
	model := r.ResponseModel
	if model == "" {
		model = e.cfg.Model
	}
	m := chat.Message{Role: chat.RoleAssistant, Timestamp: time.Now(), StopReason: chat.StopReason(r.StopReason), Metadata: map[string]any{"model": model}}
	// CCR counts cache reads within input, while PiG splits both cache fields out.
	if u := r.Usage; u.TotalTokens != 0 || u.Input != 0 || u.Output != 0 || u.CacheRead != 0 || u.CacheWrite != 0 {
		m.Usage = &chat.Usage{Model: model, Provider: e.provider.ID(), Input: u.Input + u.CacheRead, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output, TotalTokens: u.TotalTokens}
		if u.Reasoning != nil {
			m.Usage.Reasoning = *u.Reasoning
		}
	}
	for i, part := range r.Content {
		var b chat.ContentBlock
		var state replayState
		switch p := part.(type) {
		case ai.TextContent:
			b = chat.TextBlock(p.Text)
			state.Signature = p.TextSignature
		case ai.ThinkingContent:
			b = chat.ThinkingBlock(p.Thinking)
			state.Signature = p.ThinkingSignature
			state.Redacted = p.Redacted
		case ai.ToolCall:
			args := arguments[i]
			if len(args) == 0 {
				var err error
				args, err = p.ArgumentsJSON()
				if err != nil {
					return m, err
				}
			}
			call := chat.ToolCall{ID: p.ID, Name: p.Name, Args: args}
			if p.ArgumentsError != "" || !json.Valid(args) || bytes.TrimSpace(args)[0] != '{' {
				call.ArgsInvalid = true
				call.ArgsParseError = p.ArgumentsError
				call.ArgsRawText = string(args)
				call.Args = nil
			}
			b = chat.ToolCallBlock(call)
			state.Signature = p.ThoughtSignature
		default:
			continue
		}
		if state != (replayState{}) {
			data, err := json.Marshal(state)
			if err != nil {
				return m, err
			}
			b.ProviderState = &chat.ProviderState{Provider: e.provider.ID(), Model: e.cfg.Model, Data: data}
		}
		m.Content = append(m.Content, b)
	}
	return m, nil
}
