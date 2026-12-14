package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +case:id=pig_router_cooldown,desc=`the preferred endpoint returns 429 with Retry-After before any output`,expect=`one provider attempt then fallback, and subsequent calls skip the cooling endpoint`
func TestPiGRateLimitUsesRouterCooldown(t *testing.T) {
	for _, protocol := range []string{"openai", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			var attempts atomic.Int32
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.Header().Set("Retry-After", "120")
				http.Error(w, `{"error":{"type":"rate_limit_error","message":"too many requests"}}`, 429)
			}))
			defer first.Close()
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeModelStream(t, w, `{"model":"second","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			}))
			defer second.Close()
			client := NewRouter([]ResolvedEndpoint{{Protocol: protocol, URL: first.URL, Model: "first", Token: "fake"}, {URL: second.URL, Model: "second", Alias: "backup"}}, RoutingOptions{CallTimeout: 3 * time.Second})
			var facts []chat.ModelAttempt
			ctx := ObserveAttempts(t.Context(), func(_ context.Context, a chat.ModelAttempt, _ error) { facts = append(facts, a) })
			for range 2 {
				result, err := Call(ctx, client, chat.LLMRequest{Messages: []chat.Message{chat.UserMsg("start")}})
				if err != nil || ResponseAlias(result) != "backup" {
					t.Fatalf("result=%v err=%v", result, err)
				}
			}
			if attempts.Load() != 1 || len(facts) != 3 || facts[0].ErrorKind != "rate_limit" || !facts[0].WillFailover || facts[0].Published {
				t.Fatalf("requests=%d attempts=%+v", attempts.Load(), facts)
			}
			route := &client.(*configuredModel).model.(*router).routes[0]
			if time.Unix(0, route.until.Load()).Before(time.Now().Add(time.Minute)) {
				t.Fatal("Retry-After was lost")
			}
		})
	}
}

// +case:id=pig_provider_replay,desc=`a signed Anthropic tool call is followed by a tool result`,expect=`only a matching endpoint and model receive the signature, and all receive a paired tool result`
func TestPiGReplayScopeAndToolResult(t *testing.T) {
	bodies := make(chan map[string]any, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		bodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range []struct{ event, data string }{
			{"message_start", `"message":{"id":"m","type":"message","role":"assistant","model":"alias","content":[],"usage":{"input_tokens":1}}`},
			{"content_block_start", `"index":0,"content_block":{"type":"thinking","thinking":""}`},
			{"content_block_delta", `"index":0,"delta":{"type":"thinking_delta","thinking":"plan"}`},
			{"content_block_delta", `"index":0,"delta":{"type":"signature_delta","signature":"private-signature"}`},
			{"content_block_stop", `"index":0`},
			{"content_block_start", `"index":1,"content_block":{"type":"tool_use","name":"inspect","id":"call_1","input":{}}`},
			{"content_block_delta", `"index":1,"delta":{"type":"input_json_delta","partial_json":"{\"file\":\"x.go\"}"}`},
			{"content_block_stop", `"index":1`},
			{"message_delta", `"delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}`},
			{"message_stop", `"id":"m"`},
		} {
			fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,%s}\n\n", part.event, part.event, part.data)
		}
	})
	first := httptest.NewServer(handler)
	defer first.Close()
	second := httptest.NewServer(handler)
	defer second.Close()
	cfg := ResolvedEndpoint{Protocol: "anthropic", URL: first.URL, Token: "fake", Model: "test"}
	req := chat.LLMRequest{Messages: []chat.Message{chat.UserMsg("review")}, Tools: []chat.ToolSpec{{Name: "inspect", Strict: new(true), DeferLoading: true, Parameters: map[string]any{"type": "object"}}}}
	result, err := Call(t.Context(), NewModel(cfg), req)
	if err != nil {
		t.Fatal(err)
	}
	initial := <-bodies
	schema := initial["tools"].([]any)[0].(map[string]any)
	if schema["strict"] != true || schema["defer_loading"] != true {
		t.Fatalf("lost tool options: %+v", schema)
	}
	calls := result.Message.ToolCalls()
	if result.Message.StopReason != chat.StopReasonToolUse || len(calls) != 1 || string(calls[0].Args) != `{"file":"x.go"}` {
		t.Fatalf("response=%+v", result)
	}
	req.Messages = append(req.Messages, result.Message, chat.ToolResultMsg("call_1", json.RawMessage(`"done"`), false))
	for _, target := range []struct {
		url, model string
		signed     bool
	}{{first.URL, "test", true}, {first.URL, "other", false}, {second.URL, "test", false}} {
		cfg.URL, cfg.Model = target.url, target.model
		if _, err := Call(t.Context(), NewModel(cfg), req); err != nil {
			t.Fatal(err)
		}
		body := <-bodies
		messages := body["messages"].([]any)
		blocks := messages[1].(map[string]any)["content"].([]any)
		if got := blocks[0].(map[string]any)["signature"] == "private-signature"; got != target.signed {
			t.Fatalf("expected signed=%t, got %+v", target.signed, blocks)
		}
		tool := blocks[len(blocks)-1].(map[string]any)
		receipt := messages[2].(map[string]any)["content"].([]any)[0].(map[string]any)
		if tool["id"] != "call_1" || receipt["tool_use_id"] != "call_1" {
			t.Fatalf("lost tool pairing %v", messages)
		}
	}
}

// +case:id=pig_openai_replay,desc=`tool arguments arrive as multiple streaming chunks`,expect=`CCR keeps the exact arguments and accounts for cached input only once`
func TestPiGOpenAIStreamArgumentsAndUsage(t *testing.T) {
	for _, args := range []string{`{"file":"x.go"}`, `{"file":"x.go"`} {
		t.Run(args, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: "+`{"model":"actual","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call1","type":"function","function":{"name":"inspect","arguments":%q}}]}}]}`+"\n\n", args[:5])
				fmt.Fprintf(w, "data: "+`{"model":"actual","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens":3,"total_tokens":10}}`+"\n\ndata: [DONE]\n\n", args[5:])
			}))
			defer server.Close()
			result, err := Call(t.Context(), NewModel(ResolvedEndpoint{URL: server.URL, Model: "selected"}), chat.LLMRequest{Messages: []chat.Message{chat.UserMsg("review")}, Tools: []chat.ToolSpec{{Name: "inspect", Parameters: map[string]any{"type": "object"}}}})
			if err != nil {
				t.Fatal(err)
			}
			usage := result.Message.Usage
			if usage == nil || usage.TotalTokens != 10 || usage.Input != 2 || usage.CacheRead != 5 || usage.PromptTokens() != 7 || usage.Output != 3 {
				t.Fatalf("usage=%+v", usage)
			}
			calls := result.Message.ToolCalls()
			if len(calls) != 1 {
				t.Fatalf("calls=%+v", calls)
			}
			call := calls[0]
			if json.Valid([]byte(args)) {
				if call.ArgsInvalid || string(call.Args) != args {
					t.Fatalf("arguments=%+v", call)
				}
			} else if !call.ArgsInvalid || call.ArgsRawText != args || len(call.Args) > 0 {
				t.Fatalf("invalid arguments silently repaired: %+v", call)
			}
		})
	}
}

func TestPiGRequiresExplicitEndpoint(t *testing.T) {
	for _, protocol := range []string{"anthropic", "openai"} {
		model := NewModel(ResolvedEndpoint{Protocol: protocol, Model: "test"})
		if _, err := Call(t.Context(), model, chat.LLMRequest{}); err == nil {
			t.Fatalf("%s defaulted to an unconfigured endpoint", protocol)
		}
	}
}
