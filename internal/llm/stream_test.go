package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Pi-in-Go/PiG/ai"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

func TestNativeStreamPublishesProgressBeforeCompletion(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request["stream"] != true {
			t.Error("provider request is not streaming")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ready\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	defer unblock()
	budget := NewBudgetModel(NewModel(ResolvedEndpoint{URL: server.URL, Model: "test"}), 10, nil)
	progress := false
	executor := chat.NewModelExecutor(chat.ModelExecutorConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result, err := executor.Call(ctx, budget, chat.ModelExecution{
		Execution: chat.Execution{ID: "stream", Kind: chat.ExecutionKindModel, Attempt: 1},
		Request:   chat.LLMRequest{Messages: []chat.Message{chat.UserMsg("test")}},
		OnProgress: func(event ai.AssistantMessageEvent) error {
			if delta, ok := event.(ai.TextDeltaEvent); ok && delta.Delta == "ready" {
				progress = true
				unblock()
			}
			return nil
		},
	})
	if _, ok := result.Terminal.(ai.DoneEvent); !ok {
		t.Fatalf("missing native completion: %T", result.Terminal)
	}
	if err != nil || !progress || result.Message.TextContent() != "ready" || budget.Used() != 5 {
		t.Fatalf("result=%+v progress=%v budget=%d err=%v", result, progress, budget.Used(), err)
	}
}

type failedStreamModel struct{ report bool }

func (m failedStreamModel) Generate(ctx context.Context, _ chat.LLMRequest, _ chat.ModelProgress) (*chat.LLMResponse, error) {
	usage := &chat.Usage{Input: 3, Output: 7, Reasoning: 5}
	if m.report {
		reportAttempt(ctx, chat.ModelAttempt{Index: 1, Usage: usage}, errors.New("failed"))
	}
	return &chat.LLMResponse{Message: chat.Message{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.ThinkingBlock("partial")}, Usage: usage}}, errors.New("failed")
}

func TestStreamingBudgetChargesFailedUsageOnce(t *testing.T) {
	for _, report := range []bool{false, true} {
		t.Run(fmt.Sprint(report), func(t *testing.T) {
			budget := NewBudgetModel(failedStreamModel{report: report}, 10, nil)
			response, err := Call(t.Context(), budget, chat.LLMRequest{})
			if err == nil || response.Message.Usage == nil || response.Message.Usage.Reasoning != 5 || budget.Used() != 10 {
				t.Fatalf("response=%+v used=%d err=%v", response, budget.Used(), err)
			}
			if _, err = Call(t.Context(), budget, chat.LLMRequest{}); !errors.Is(err, ErrTokenBudget) {
				t.Fatalf("budget admission=%v", err)
			}
		})
	}
}

// +case:id=progress_rejected,desc=`the agent rejects a delta while the provider is still writing`,expect=`cancel the request, preserve the callback error and never fail over`
func TestProgressFailureCancelsProvider(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	stop := errors.New("consumer stopped")
	var attempts []chat.ModelAttempt
	observed := ObserveAttempts(ctx, func(_ context.Context, attempt chat.ModelAttempt, _ error) { attempts = append(attempts, attempt) })
	model := NewRouter([]ResolvedEndpoint{{Model: "first", URL: server.URL}, {Model: "second", URL: server.URL}}, RoutingOptions{})
	_, err := model.Generate(observed, chat.LLMRequest{Messages: []chat.Message{chat.UserMsg("test")}}, func(event ai.AssistantMessageEvent) error {
		if _, ok := event.(ai.TextDeltaEvent); ok {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || len(attempts) != 1 || !attempts[0].Published || attempts[0].WillFailover {
		t.Fatalf("err=%v attempts=%v", err, attempts)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatalf("request remained open: %v", ctx.Err())
	}
}
