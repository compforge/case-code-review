package harness

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pi "github.com/Pi-in-Go/PiG/agent"
	"github.com/Pi-in-Go/PiG/ai"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/llm"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +case:id=pig_progress_before_done,desc=`a routed provider waits for the agent to consume a delta`,expect=`PiG sees live updates, one assistant start and the native usage and provider identity on completion`
func TestPiGAgentReceivesProgressBeforeProviderFinishes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	seen := make(chan struct{})
	var once sync.Once
	var attempts atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		attempts.Add(1)
		http.Error(w, "rate limited", 429)
	}))
	defer primary.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"id":"reply","model":"backup","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"plan"}}]}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"id":"reply","model":"backup","choices":[{"index":0,"delta":{"content":"ready"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-seen:
		case <-req.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		fmt.Fprint(w, "data: "+`{"id":"reply","model":"backup","choices":[{"index":0,"delta":{"content":" now"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	router := llm.NewRouter([]llm.ResolvedEndpoint{{Model: "first", URL: primary.URL}, {Model: "backup", URL: server.URL}}, llm.RoutingOptions{})
	budget := llm.NewBudgetModel(router, 100, nil)
	prompts := []chat.AgentMessage{chat.UserMsg("review")}
	e, err := NewExecution(ExecutionSpec{ChatModel: budget, Messages: prompts, NaturalCompletion: true, MaxTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	r := &piRun{Execution: e, materials: msg.NewMaterialSet(nil), accepted: make(map[any]chat.AgentMessage)}
	r.executor = e.newModelExecutor(nil, nil)
	var text, thinking strings.Builder
	var final *pi.AssistantMessage
	var starts int
	r.agent, err = pi.NewAgent(pi.AgentOptions{
		Model: &ai.Model{ID: "pool"}, MaxTurns: 1,
		TransformContext: r.transform, ConvertToLlm: r.convert, StreamFn: r.stream, PrepareRequest: r.prepare, FinishTurn: r.finishTurn,
		AfterEvent: func(event pi.AgentEvent) error {
			switch ev := event.(type) {
			case pi.MessageStartEvent:
				if ev.Message.Assistant != nil {
					starts++
				}
			case pi.MessageUpdateEvent:
				switch part := ev.AssistantMessageEvent.(type) {
				case ai.ThinkingDeltaEvent:
					thinking.WriteString(part.Delta)
				case ai.TextDeltaEvent:
					text.WriteString(part.Delta)
					once.Do(func() { close(seen) })
				}
			case pi.MessageEndEvent:
				final = ev.Message.Assistant
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = r.agent.PromptMessages(ctx, reviewInputs(prompts))
	r.streams.Wait()
	if err != nil || r.streamErr != nil || ctx.Err() != nil {
		t.Fatalf("agent=%v provider=%v context=%v", err, r.streamErr, ctx.Err())
	}
	if attempts.Load() != 1 || starts != 1 || text.String() != "ready now" || thinking.String() != "plan" {
		t.Fatalf("attempts=%d starts=%d text=%q thinking=%q", attempts.Load(), starts, text.String(), thinking.String())
	}
	if final == nil || final.ModelID != "backup" || final.Provider == "" || final.API != ai.APIOpenAICompletions || final.Usage == nil || final.Usage.TotalTokens != 7 || budget.Used() != 7 {
		t.Fatalf("message=%+v used=%d", final, budget.Used())
	}
}

// +case:id=pig_invalid_argument_delta,desc=`a provider ends a tool call with an incomplete JSON object`,expect=`even a permissive tool cannot run with silently repaired arguments`
func TestPiGTruncatedToolInputNeverExecutes(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"model":"test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"bad","type":"function","function":{"name":"code_comment","arguments":"{\"value\":1"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	spec := ExecutionSpec{
		ChatModel: llm.NewModel(llm.ResolvedEndpoint{URL: server.URL, Model: "test"}),
		Messages:  []chat.AgentMessage{chat.UserMsg("review")}, MaxTurns: 1,
		ToolDefs: []llm.ToolDef{toolDef("code_comment")}, CompletionTool: "code_comment",
		ToolHandler: toolHandlerFunc(func(context.Context, ToolRequest) (tool.TaskCheckpoint, bool) {
			calls.Add(1)
			return tool.TaskCheckpoint{Completed: true}, true
		}),
	}
	result, err := runExecution(ctx, spec)
	if ctx.Err() != nil || calls.Load() != 0 || result.ToolErrors != 1 || result.State == OutcomeCompleted {
		t.Fatalf("result=%+v calls=%d err=%v", result, calls.Load(), err)
	}
}

// +case:id=pig_partial_failure,desc=`a provider reports overflow after publishing text`,expect=`no compression retry or endpoint replay, and no partial assistant in the Lane`
func TestPiGPublishedOutputPreventsOverflowRetry(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"error":{"message":"context_length_exceeded","type":"server_error"}}`+"\n\n")
	}))
	defer server.Close()
	lane := &LoopSession{}
	defer lane.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	model := llm.NewRouter([]llm.ResolvedEndpoint{{URL: server.URL, Model: "a"}, {URL: server.URL, Model: "b"}}, llm.RoutingOptions{})
	result, err := runExecution(ctx, ExecutionSpec{
		ChatModel: model, LoopSession: lane, MaxTurns: 2, ContextWindow: 10000, NaturalCompletion: true,
		Messages: []chat.AgentMessage{msg.FixedText("user", "review"), msg.Text("user", strings.Repeat("previous evidence ", 100))},
	})
	if err == nil || !chat.IsContextOverflow(err) || result.State != OutcomeLLMError || requests.Load() != 1 || len(lane.state.Messages) != 2 {
		t.Fatalf("state=%s requests=%d history=%d err=%v", result.State, requests.Load(), len(lane.state.Messages), err)
	}
}

func TestPiGCancellationDrainsProvider(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	closed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer close(closed)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":"before abort"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		cancel()
		select {
		case <-req.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("request did not stop")
		}
	}))
	defer server.Close()
	_, err := runExecution(ctx, ExecutionSpec{
		ChatModel: llm.NewModel(llm.ResolvedEndpoint{Model: "test", URL: server.URL}),
		Messages:  []chat.AgentMessage{chat.UserMsg("start")}, NaturalCompletion: true,
	})
	if err == nil || ctx.Err() != context.Canceled {
		t.Fatalf("err=%v caller=%v", err, ctx.Err())
	}
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Fatal("provider did not exit")
	}
}
