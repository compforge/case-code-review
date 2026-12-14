package llm

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/Pi-in-Go/PiG/ai"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

func (e *endpoint) request(req chat.LLMRequest, c chat.CallConfig) (ai.TranscriptContext, ai.StreamOptions, error) {
	tools := req.Tools
	opts := ai.StreamOptions{Fetch: e.client, MaxRetries: new(0), CacheRetention: ai.CacheRetentionNone, MaxTokens: c.MaxTokens}
	anthropic := e.api == ai.APIAnthropicMessages
	if anthropic && c.ResponseFormat != nil && c.ResponseFormat.Type == chat.ResponseFormatJSONObject {
		return ai.TranscriptContext{}, opts, fmt.Errorf("response_format json_object has no Messages API equivalent")
	}
	if anthropic && opts.MaxTokens == 0 {
		opts.MaxTokens = 8192
	}
	if c.Temperature != nil {
		opts.Temperature = *c.Temperature
		opts.TemperatureSet = true
	}
	var err error
	opts.ToolChoice, err = toolChoice(c.ToolChoice, anthropic)
	if err != nil {
		return ai.TranscriptContext{}, opts, err
	}
	extra := e.overrides(c)
	input, err := e.transcript(req, extra)
	if err != nil {
		return ai.TranscriptContext{}, opts, err
	}
	if !anthropic {
		opts.SamplingParams = extra
	}
	toolOptions := slices.ContainsFunc(tools, func(t chat.ToolSpec) bool { return t.Strict != nil || t.DeferLoading })
	if (anthropic && len(extra) > 0) || toolOptions {
		// PiG keeps the encoded provider structs private. Apply only CCR's explicit
		// options, leaving message and tool conversion to PiG.
		opts.OnPayload = func(payload any, _ *ai.Model) (any, error) {
			raw, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				return nil, err
			}
			if anthropic {
				maps.Copy(body, extra)
			}
			if toolOptions {
				schemas, _ := body["tools"].([]any)
				if len(schemas) != len(tools) {
					return nil, fmt.Errorf("expected %d tool definitions, got %d", len(tools), len(schemas))
				}
				for i, t := range tools {
					schema, _ := schemas[i].(map[string]any)
					if !anthropic {
						schema, _ = schema["function"].(map[string]any)
					}
					if schema["name"] != t.Name {
						return nil, fmt.Errorf("missing tool definition %q", t.Name)
					}
					if t.Strict != nil {
						schema["strict"] = *t.Strict
					}
					if t.DeferLoading {
						schema["defer_loading"] = true
					}
				}
			}
			return body, nil
		}
	}
	return input, opts, nil
}

// Keep the individual Anthropic system blocks for CCR's explicit cache
// breakpoint. PiG's shorthand folds them into one system prompt.
func (e *endpoint) transcript(req chat.LLMRequest, extra map[string]any) (ai.TranscriptContext, error) {
	var input ai.Context
	for _, t := range req.Tools {
		schema, ok := t.Parameters.(map[string]any)
		if !ok {
			data, err := json.Marshal(t.Parameters)
			if err != nil {
				return ai.TranscriptContext{}, err
			}
			if err = json.Unmarshal(data, &schema); err != nil {
				return ai.TranscriptContext{}, err
			}
		}
		input.Tools = append(input.Tools, ai.ToolSchema{Name: t.Name, Description: t.Description, Parameters: schema})
	}
	var system []map[string]any
	var cacheSet bool
	native := req.PiMessages
	if native == nil {
		var err error
		native, err = PiMessages(req.Messages)
		if err != nil {
			return ai.TranscriptContext{}, err
		}
	}
	if len(native) != len(req.Messages) {
		return ai.TranscriptContext{}, fmt.Errorf("PiG request has %d messages for %d projected entries", len(native), len(req.Messages))
	}
	for i, m := range native {
		msg := req.Messages[i]
		switch v := m.(type) {
		case ai.SystemMessage:
			if e.api == ai.APIAnthropicMessages && len(input.Messages) == 0 {
				block := map[string]any{"type": "text", "text": msg.TextContent()}
				_, cacheSet = msg.Metadata["cache_control"]
				if msg.Metadata["cache_control"] == "ephemeral" {
					block["cache_control"] = map[string]any{"type": "ephemeral"}
				}
				system = append(system, block)
				continue
			}

		case ai.AssistantMessage:
			// Only the selected endpoint may restore provider-specific state.
			v.API, v.Provider, v.Model = e.api, e.provider.ID(), e.cfg.Model
			if slices.ContainsFunc(msg.Content, func(b chat.ContentBlock) bool { return b.ProviderState != nil }) {
				var err error
				v, err = replay(msg, ai.AssistantMessage{API: v.API, Provider: v.Provider, Model: v.Model})
				if err != nil {
					return ai.TranscriptContext{}, err
				}
			}
			m = v
		}
		input.Messages = append(input.Messages, m)
	}
	if len(system) > 0 {
		if !cacheSet {
			system[len(system)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		extra["system"] = system
	}
	return ai.NormalizeContext(input), nil
}

// PiMessages renders the provider-independent conversation for PiG and for
// one-shot model calls. Signatures are attached after routing.
func PiMessages(messages []chat.Message) ([]ai.Message, error) {
	out := make([]ai.Message, 0, len(messages))
	names := make(map[string]string)
	for _, msg := range messages {
		var m ai.Message
		switch msg.Role {
		case chat.RoleSystem:
			m = ai.SystemMessage{Content: ai.SystemText(msg.TextContent())}
		case chat.RoleUser, chat.RoleTool:
			var blocks ai.UserContentBlocks
			for _, b := range msg.Content {
				if b.Type == "image" {
					if b.Image == nil || len(b.Image.Data) == 0 {
						return nil, fmt.Errorf("PiG requires inline image data")
					}
					blocks = append(blocks, ai.ImageContent{MimeType: b.Image.MIME, Data: base64.StdEncoding.EncodeToString(b.Image.Data)})
				} else {
					blocks = append(blocks, ai.TextContent{Text: b.Text})
				}
			}
			if msg.Role == chat.RoleUser {
				var content ai.UserContent = blocks
				if len(blocks) == 1 {
					if text, ok := blocks[0].(ai.TextContent); ok {
						content = ai.UserText(text.Text)
					}
				}
				m = ai.UserMessage{Content: content}
				break
			}
			id, _ := msg.Metadata["tool_call_id"].(string)
			failed, _ := msg.Metadata["is_error"].(bool)
			result := ai.ToolResultMessage{ToolCallID: id, ToolName: names[id], IsError: failed}
			for _, b := range blocks {
				result.Content = append(result.Content, b.(ai.ToolResultMessageContent))
			}
			m = result
		case chat.RoleAssistant:
			assistant, err := replay(msg, ai.AssistantMessage{})
			if err != nil {
				return nil, err
			}
			for _, b := range assistant.Content {
				if tool, ok := b.(ai.ToolCall); ok {
					names[tool.ID] = tool.Name
				}
			}
			m = assistant
		default:
			return nil, fmt.Errorf("unsupported message role %q", msg.Role)
		}
		out = append(out, m)
	}
	return out, nil
}

func toolChoice(choice any, anthropic bool) (any, error) {
	switch v := choice.(type) {
	case nil:
		return nil, nil
	case string:
		if !anthropic {
			return v, nil
		}
		if v == "required" {
			v = "any"
		}
		return map[string]any{"type": v}, nil
	case map[string]any:
		name, _ := v["name"].(string)
		if fn, ok := v["function"].(map[string]any); ok {
			name, _ = fn["name"].(string)
		}
		if anthropic {
			return map[string]any{"type": "tool", "name": name}, nil
		}
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}, nil
	default:
		return nil, fmt.Errorf("unsupported tool choice %T", choice)
	}
}

func (e *endpoint) overrides(c chat.CallConfig) map[string]any {
	extra := map[string]any{}
	maps.Copy(extra, e.cfg.ExtraBody)
	// A vendor override must not replace the routed endpoint's model,
	// reviewed messages, executable tools or transport mode.
	for _, key := range []string{"model", "messages", "system", "tools", "stream"} {
		delete(extra, key)
	}
	if c.MaxTokens > 0 {
		delete(extra, "max_tokens")
		delete(extra, "max_completion_tokens")
	}
	if c.Temperature != nil {
		delete(extra, "temperature")
	}
	if c.ToolChoice != nil {
		delete(extra, "tool_choice")
	}
	if c.ResponseFormat != nil && e.api == ai.APIOpenAICompletions {
		extra["response_format"] = c.ResponseFormat
	}
	if c.PromptCacheKey != "" && e.api == ai.APIOpenAICompletions {
		extra["prompt_cache_key"] = c.PromptCacheKey
	}
	effort := chat.NormalizeThinkingLevel(c.ThinkingLevel)
	if effort == "" && c.ThinkingBudget <= 0 {
		return extra
	}
	delete(extra, "thinking")
	delete(extra, "reasoning_effort")
	if e.api == ai.APIOpenAICompletions {
		if effort == "off" {
			effort = "none"
		}
		if effort != "" {
			extra["reasoning_effort"] = string(effort)
		}
		return extra
	}
	output := map[string]any{}
	if defaults, ok := extra["output_config"].(map[string]any); ok {
		maps.Copy(output, defaults)
	}
	delete(output, "effort")
	switch {
	case effort == "off":
		extra["thinking"] = map[string]any{"type": "disabled"}
	case c.ThinkingBudget > 0:
		extra["thinking"] = map[string]any{"type": "enabled", "budget_tokens": c.ThinkingBudget}
	default:
		extra["thinking"] = map[string]any{"type": "adaptive"}
	}
	if effort != "" && effort != "off" {
		output["effort"] = string(effort)
	}
	if len(output) > 0 {
		extra["output_config"] = output
	} else {
		delete(extra, "output_config")
	}
	return extra
}
