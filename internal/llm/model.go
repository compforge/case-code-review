package llm

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Pi-in-Go/PiG/ai"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// Both a single PiG endpoint and the router stream through the same
// configuredModel. Aggregate callers use Call to consume that stream.
type modelStream interface {
	GenerateStream(context.Context, []chat.Message, []chat.ToolSpec, ...chat.CallOption) (<-chan chat.StreamEvent, error)
}

// configuredModel applies CCR's connection policy to native calls.
// PiG serializes provider requests. CCR owns routing and call budgets.
//
// +spec=`Native Harness requests retain message metadata, raw provider history and all call options`
// +link=component://docs/harness.md
type configuredModel struct {
	model    modelStream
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

func (c *configuredModel) newModel() (modelStream, error) {
	base := strings.TrimSuffix(c.cfg.URL, "/chat/completions")
	if c.protocol == "anthropic" {
		base = strings.TrimSuffix(c.cfg.URL, "/v1/messages")
	}
	// An empty base would make PiG silently select a public provider.
	origin, err := url.Parse(base)
	if err != nil || origin.Host == "" || (origin.Scheme != "https" && origin.Scheme != "http") {
		return nil, fmt.Errorf("llm: invalid %s endpoint URL", c.protocol)
	}
	// Scope opaque provider replay state to the configured endpoint.
	endpointID := sha256.Sum256([]byte(c.cfg.URL))
	httpClient := &http.Client{
		Timeout:   c.cfg.Timeout,
		Transport: &clientTransport{cfg: c.cfg, anthropic: c.protocol == "anthropic"},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Host != origin.Host || req.URL.Scheme != origin.Scheme || len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	id := fmt.Sprintf("%s-%x", c.protocol, endpointID[:8])
	ep := &endpoint{cfg: c.cfg, client: httpClient, api: ai.APIOpenAICompletions}
	if c.protocol == "anthropic" {
		ep.api = ai.APIAnthropicMessages
		ep.provider = ai.NewAnthropicProvider(ai.AnthropicConfig{ProviderID: id, BaseURL: base, APIKey: c.cfg.APIKey, Model: c.cfg.Model})
	} else {
		ep.provider = ai.NewOpenAIProvider(ai.OpenAIConfig{ProviderID: id, BaseURL: base, APIKey: c.cfg.APIKey, Model: c.cfg.Model,
			Compat: &ai.OpenAICompat{MaxTokensField: "max_tokens", SupportsStore: new(false), SupportsDeveloperRole: new(false), SupportsReasoningReplay: new(true)},
		})
	}
	return ep, nil
}

func (c *configuredModel) Generate(ctx context.Context, messages []chat.Message, tools []chat.ToolSpec, opts ...chat.CallOption) (*chat.LLMResponse, error) {
	return Call(ctx, c, chat.LLMRequest{Messages: messages, Tools: tools, Config: new(chat.ResolveCallConfig(opts))})
}
func (c *configuredModel) SupportsTools() bool { return c.model != nil }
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
	stream, err := c.model.GenerateStream(traced, messages, tools, opts...)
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

type requestTraceKey struct{}
type clientTransport struct {
	cfg       ModelConfig
	anthropic bool
}

// Authentication policy and transport progress belong to CCR's connection
// configuration; PiG handles the wire protocol.
func (t *clientTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("User-Agent", userAgent(""))
	// Only send credentials selected by CCR, including on keyless local endpoints.
	request.Header.Del("X-Api-Key")
	request.Header.Del("Authorization")
	if t.cfg.APIKey != "" {
		header := "authorization"
		if t.anthropic {
			header, _ = NormalizeAuthHeader(t.cfg.AuthHeader)
		}
		if header == "x-api-key" {
			request.Header.Set(header, t.cfg.APIKey)
		} else {
			request.Header.Set("Authorization", "Bearer "+t.cfg.APIKey)
		}
	}
	next := http.DefaultTransport.RoundTrip
	if progress, ok := request.Context().Value(requestTraceKey{}).(*requestTrace); ok {
		return progress.middleware(request, next)
	}
	return next(request)
}
