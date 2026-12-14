package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	lite "github.com/voocel/litellm"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

type endpoint struct {
	provider  lite.Provider
	cfg       ModelConfig
	anthropic bool
}

func (e *endpoint) SupportsTools() bool { return true }
func (e *endpoint) Generate(ctx context.Context, msgs []chat.Message, tools []chat.ToolSpec, opts ...chat.CallOption) (*chat.LLMResponse, error) {
	return Call(ctx, e, chat.LLMRequest{Messages: msgs, Tools: tools, Config: new(chat.ResolveCallConfig(opts))})
}
func (e *endpoint) request(msgs []chat.Message, tools []chat.ToolSpec, c chat.CallConfig) (*lite.Request, error) {
	req := &lite.Request{Model: e.cfg.Model, Temperature: c.Temperature, ProviderOptions: lite.ProviderOptions{}}
	for k, v := range e.cfg.ExtraBody {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		req.ProviderOptions[k] = raw
	}
	if c.PromptCacheKey != "" && !e.anthropic {
		req.ProviderOptions["prompt_cache_key"], _ = json.Marshal(c.PromptCacheKey)
	}
	if c.MaxTokens > 0 {
		req.MaxTokens = &c.MaxTokens
	} else if e.anthropic {
		req.MaxTokens = new(8192)
	}
	if c.ResponseFormat != nil {
		req.ResponseFormat = &lite.ResponseFormat{Type: lite.ResponseFormatType(c.ResponseFormat.Type)}
	}
	effort := chat.NormalizeThinkingLevel(c.ThinkingLevel)
	if effort != "" || c.ThinkingBudget > 0 {
		delete(req.ProviderOptions, "thinking")
		delete(req.ProviderOptions, "reasoning_effort")
		if raw := req.ProviderOptions["output_config"]; e.anthropic && raw != nil {
			var output map[string]any
			if err := json.Unmarshal(raw, &output); err != nil {
				return nil, err
			}
			delete(output, "effort")
			req.ProviderOptions["output_config"], _ = json.Marshal(output)
		}
		req.Thinking = &lite.Thinking{Effort: string(effort)}
		if effort == "off" {
			req.Thinking = &lite.Thinking{Disabled: true}
		}
		if c.ThinkingBudget > 0 {
			req.Thinking.BudgetTokens = &c.ThinkingBudget
		}
	}
	switch choice := c.ToolChoice.(type) {
	case string:
		req.ToolChoice = &lite.ToolChoice{Mode: lite.ToolChoiceMode(choice)}
	case map[string]any:
		name, _ := choice["name"].(string)
		if fn, ok := choice["function"].(map[string]any); ok {
			name, _ = fn["name"].(string)
		}
		req.ToolChoice = &lite.ToolChoice{Name: name}
	case nil:
	default:
		return nil, fmt.Errorf("unsupported tool choice %T", choice)
	}
	for _, tool := range tools {
		t, err := lite.NewTool(tool.Name, tool.Description, tool.Parameters)
		if err != nil {
			return nil, err
		}
		t.Strict, t.Deferred = tool.Strict, tool.DeferLoading
		req.Tools = append(req.Tools, t)
	}
	for _, m := range msgs {
		msg := lite.Message{Role: lite.Role(m.Role)}
		for _, b := range m.Content {
			var part lite.Block
			state := (*lite.ProviderState)(b.ProviderState)
			if state != nil && (state.Provider != e.provider.Name() || state.Model != "" && state.Model != e.cfg.Model) {
				state = nil
			}
			switch b.Type {
			case "image":
				if b.Image == nil {
					return nil, fmt.Errorf("missing image content")
				}
				part = lite.ImageBlock{URL: b.Image.URL, MIME: b.Image.MIME, Data: b.Image.Data, State: state}
			case "thinking":
				part = lite.ReasoningBlock{Text: b.Thinking, State: state}
			case "toolCall":
				if b.ToolCall == nil {
					return nil, fmt.Errorf("missing tool call")
				}
				t := b.ToolCall
				part = lite.ToolUseBlock{ID: t.ID, Name: t.Name, Arguments: string(t.Args), State: state}
			default:
				text := lite.TextBlock{Text: b.Text, State: state}
				if e.anthropic && m.Metadata["cache_control"] == "ephemeral" {
					text.Cache = &lite.CacheControl{}
				}
				part = text
			}
			msg.Blocks = append(msg.Blocks, part)
		}
		if m.Role == chat.RoleTool {
			id, _ := m.Metadata["tool_call_id"].(string)
			failed, _ := m.Metadata["is_error"].(bool)
			msg.Blocks = []lite.Block{lite.ToolResultBlock{ToolUseID: id, IsError: failed, Content: msg.Blocks}}
		}
		req.Messages = append(req.Messages, msg)
	}
	return req, nil
}
func (e *endpoint) GenerateStream(ctx context.Context, msgs []chat.Message, tools []chat.ToolSpec, opts ...chat.CallOption) (<-chan chat.StreamEvent, error) {
	req, err := e.request(msgs, tools, chat.ResolveCallConfig(opts))
	if err != nil {
		return nil, err
	}
	stream, err := e.provider.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	events := make(chan chat.StreamEvent, 1)
	go func() {
		defer close(events)
		defer stream.Close()
		response, err := lite.Handle(stream, func(event lite.Event) error {
			var delta chat.StreamEvent
			switch v := event.(type) {
			case lite.TextDelta:
				delta = chat.StreamEvent{Type: chat.StreamEventTextDelta, Delta: v.Text}
			case lite.ReasoningDelta:
				delta = chat.StreamEvent{Type: "thinking_delta", Delta: v.Text}
			case lite.ToolUseDelta:
				delta = chat.StreamEvent{Type: "tool_delta", Delta: v.Arguments}
			default:
				return nil
			}
			select {
			case events <- delta:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		terminal := chat.StreamEvent{Type: chat.StreamEventDone, Err: err}
		if err != nil {
			terminal.Type = chat.StreamEventError
		}
		if response != nil {
			terminal.Message = providerMessage(response, e.cfg.Model)
			terminal.StopReason = terminal.Message.StopReason
		}
		select {
		case events <- terminal:
		case <-ctx.Done():
		}
	}()
	return events, nil
}

func providerMessage(r *lite.Response, fallback string) chat.Message {
	model := r.Model
	if model == "" {
		model = fallback
	}
	m := chat.Message{Role: chat.RoleAssistant, Timestamp: time.Now(), StopReason: chat.StopReason(r.FinishReason), Metadata: map[string]any{"model": model}}
	if r.FinishReason == lite.FinishReasonToolCall {
		m.StopReason = chat.StopReasonToolUse
	}
	if u := r.Usage; u != (lite.Usage{}) {
		m.Usage = &chat.Usage{Model: model, Provider: r.Provider, Input: max(0, u.InputTokens-u.CacheWriteTokens), CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens, Output: u.OutputTokens, Reasoning: u.ReasoningTokens, TotalTokens: u.InputTokens + u.OutputTokens}
	}
	for _, part := range r.Blocks {
		var b chat.ContentBlock
		switch p := part.(type) {
		case lite.ImageBlock:
			b = chat.ContentBlock{Type: "image", Image: &chat.ImageData{URL: p.URL, MIME: p.MIME, Data: p.Data}, ProviderState: (*chat.ProviderState)(p.State)}
		case lite.TextBlock:
			b = chat.TextBlock(p.Text)
			b.ProviderState = (*chat.ProviderState)(p.State)
		case lite.ReasoningBlock:
			b = chat.ThinkingBlock(p.Text)
			b.ProviderState = (*chat.ProviderState)(p.State)
		case lite.ToolUseBlock:
			call := chat.ToolCall{ID: p.ID, Name: p.Name, Args: json.RawMessage(p.Arguments)}
			if !json.Valid(call.Args) {
				call.ArgsInvalid = true
				call.ArgsRawText = p.Arguments
				call.Args = nil
			}
			b = chat.ToolCallBlock(call)
			b.ProviderState = (*chat.ProviderState)(p.State)
		default:
			continue
		}
		m.Content = append(m.Content, b)
	}
	return m
}
