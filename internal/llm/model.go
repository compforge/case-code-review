package llm

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/voocel/litellm/provider/anthropic"
	"github.com/voocel/litellm/provider/compat"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// configuredModel applies CCR's connection and cache policy to native calls.
// litellm serializes provider requests. CCR owns routing and call budgets.
//
// +spec=`Native Harness requests retain message metadata, raw provider history and all call options`
// +link=component://docs/harness.md
type configuredModel struct {
	model    chat.ChatModel
	err      error
	cfg      ModelConfig
	protocol string
}

func newOpenAIModel(cfg ModelConfig) *configuredModel    { return newConfiguredModel("compat", cfg) }
func newAnthropicModel(cfg ModelConfig) *configuredModel { return newConfiguredModel("anthropic", cfg) }

func newConfiguredModel(protocol string, cfg ModelConfig) *configuredModel {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}
	url := strings.TrimRight(cfg.URL, "/")
	if protocol == "anthropic" {
		if !strings.HasSuffix(url, "/v1/messages") {
			url += "/v1/messages"
		}
	} else if !strings.HasSuffix(url, "/chat/completions") {
		url += "/chat/completions"
	}
	cfg.URL = url
	client := &configuredModel{cfg: cfg, protocol: protocol}
	if cfg.Model != "" {
		client.model, client.err = client.newModel()
	}
	return client
}

func (c *configuredModel) newModel() (chat.ChatModel, error) {
	base := strings.TrimSuffix(c.cfg.URL, "/chat/completions")
	if c.protocol == "anthropic" {
		base = strings.TrimSuffix(c.cfg.URL, "/v1/messages")
	}
	// Scope opaque provider replay state to the configured endpoint.
	endpointID := sha256.Sum256([]byte(c.cfg.URL))
	httpClient := &http.Client{Timeout: c.cfg.Timeout, Transport: &clientTransport{cfg: c.cfg, anthropic: c.protocol == "anthropic"}}
	id := fmt.Sprintf("%s-%x", c.protocol, endpointID[:8])
	ep := &endpoint{cfg: c.cfg, anthropic: c.protocol == "anthropic"}
	var err error
	if ep.anthropic {
		ep.provider, err = anthropic.New(anthropic.Config{Name: id, BaseURL: base, APIKey: c.cfg.APIKey, HTTPClient: httpClient})
	} else {
		ep.provider, err = compat.New(compat.Config{Name: id, BaseURL: base, APIKey: c.cfg.APIKey, HTTPClient: httpClient})
	}
	return ep, err
}

func (c *configuredModel) Generate(ctx context.Context, messages []chat.Message, tools []chat.ToolSpec, opts ...chat.CallOption) (*chat.LLMResponse, error) {
	if c.err != nil {
		return nil, c.err
	}
	if c.model == nil {
		return nil, fmt.Errorf("llm: endpoint requires a model")
	}
	messages = cacheMessages(messages)
	progress, _ := ctx.Value(requestTraceKey{}).(*requestTrace)
	if progress == nil {
		progress = newRequestTrace()
	}
	defer progress.finish()
	ctxWithTrace := context.WithValue(ctx, requestTraceKey{}, progress)
	response, err := c.model.Generate(ctxWithTrace, messages, tools, opts...)
	if err != nil {
		return response, annotateRequestError(ctx, err, progress)
	}
	if response == nil {
		return nil, fmt.Errorf("llm: model returned no response")
	}
	return response, nil
}
func (c *configuredModel) SupportsTools() bool { return c.model != nil && c.model.SupportsTools() }
func (c *configuredModel) GenerateStream(ctx context.Context, messages []chat.Message, tools []chat.ToolSpec, opts ...chat.CallOption) (<-chan chat.StreamEvent, error) {
	if c.err != nil {
		return nil, c.err
	}
	if c.model == nil {
		return nil, fmt.Errorf("llm: endpoint requires a model")
	}
	progress, _ := ctx.Value(requestTraceKey{}).(*requestTrace)
	if progress == nil {
		progress = newRequestTrace()
	}
	traced := context.WithValue(ctx, requestTraceKey{}, progress)
	stream, err := c.model.GenerateStream(traced, cacheMessages(messages), tools, opts...)
	if err != nil {
		progress.finish()
		return nil, annotateRequestError(ctx, err, progress)
	}
	return observeStream(ctx, stream, func(message chat.Message, err error, sourceEnded bool) (chat.Message, error) {
		progress.finish()
		if err != nil {
			err = annotateRequestError(ctx, err, progress)
		}
		return message, err
	}), nil
}

func cacheMessages(messages []chat.Message) []chat.Message {
	// Cache policy changes a request-local copy, never the accepted history.
	messages = append([]chat.Message(nil), messages...)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == chat.RoleSystem {
			metadata := maps.Clone(messages[i].Metadata)
			if metadata == nil {
				metadata = make(map[string]any)
			}
			if _, exists := metadata["cache_control"]; !exists {
				metadata["cache_control"] = "ephemeral"
			}
			messages[i].Metadata = metadata
			break
		}
	}
	return messages
}

type requestTraceKey struct{}
type clientTransport struct {
	cfg       ModelConfig
	anthropic bool
}

// Authentication policy and transport progress belong to CCR's connection
// configuration; litellm handles the wire protocol.
func (t *clientTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("User-Agent", userAgent(""))
	if t.anthropic {
		header, _ := NormalizeAuthHeader(t.cfg.AuthHeader)
		if header == "" {
			header = "authorization"
		}
		value := request.Header.Get("X-Api-Key")
		if value == "" {
			value = strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		}
		request.Header.Del("X-Api-Key")
		request.Header.Del("Authorization")
		if header == "authorization" {
			value = "Bearer " + value
		}
		request.Header.Set(header, value)
	}
	next := http.DefaultTransport.RoundTrip
	if progress, ok := request.Context().Value(requestTraceKey{}).(*requestTrace); ok {
		return progress.middleware(request, next)
	}
	return next(request)
}
