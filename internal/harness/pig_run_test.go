package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/llm"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +case:id=pig_tool_repair,desc=`the endpoint requests a terminal tool without its required field`,expect=`PiG rejects it before the domain handler, then the next request carries the paired receipt and the same tool declaration`
func TestPiGValidatesAndReplaysToolCallsOverHTTP(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct {
			Messages []struct {
				Role, Content string
				ID            string `json:"tool_call_id"`
			}
			Tools []llm.ToolDef
		}
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", 400)
			return
		}
		n := requests.Add(1)
		if len(input.Tools) != 1 || input.Tools[0].Function.Name != "code_comment" || len(input.Messages) == 0 || input.Messages[0].Content != "review" {
			t.Errorf("turn %d: lost task or tool declaration: %+v", n, input)
		}
		args := "{}"
		if n == 2 {
			if len(input.Messages) != 3 || input.Messages[2].Role != "tool" || input.Messages[2].ID != "call-1" || !strings.Contains(input.Messages[2].Content, "evidence") {
				t.Errorf("missing validation receipt: %+v", input.Messages)
			}
			args = `{"evidence":"checked"}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: "+`{"model":"test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-%d","type":"function","function":{"name":"code_comment","arguments":%q}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", n, args)
	}))
	defer server.Close()
	def := toolDef("code_comment")
	def.Function.Parameters["properties"] = map[string]any{"evidence": map[string]any{"type": "string"}}
	def.Function.Parameters["required"] = []string{"evidence"}
	accepted := 0
	result, err := runExecution(t.Context(), ExecutionSpec{
		ChatModel: llm.NewModel(llm.ResolvedEndpoint{URL: server.URL, Protocol: "openai", Model: "test", Token: "fixture"}),
		Messages:  []chat.AgentMessage{msg.Text("user", "review")}, ToolDefs: []llm.ToolDef{def},
		MaxTurns: 2, CompletionTool: "code_comment", ToolHandler: toolHandlerFunc(func(_ context.Context, request ToolRequest) (tool.TaskCheckpoint, bool) {
			if request.Args["evidence"] != "checked" {
				t.Errorf("invalid call reached handler: %v", request.Args)
			}
			accepted++
			return tool.TaskCheckpoint{Completed: true}, true
		}),
	})
	if err != nil || result.State != OutcomeCompleted || result.ToolErrors != 1 || accepted != 1 || requests.Load() != 2 {
		t.Fatalf("result=%+v err=%v accepted=%d requests=%d", result, err, accepted, requests.Load())
	}
}

func TestPiGMixedBatchStopsAtAcceptedSubmission(t *testing.T) {
	response := toolCallResponseID("first", "task_done", "{}", nil)
	response.Message.Content = append(response.Message.Content, chat.ToolCallBlock(chat.ToolCall{ID: "second", Name: "read_files", Args: json.RawMessage("{}")}))
	model := &scriptedClient{responses: []*chat.LLMResponse{response}}
	session := &LoopSession{}
	defer session.Close()
	result, err := runExecution(t.Context(), ExecutionSpec{LoopSession: session, ChatModel: model, Messages: []chat.AgentMessage{msg.Text("user", "review")}, ToolDefs: []llm.ToolDef{toolDef("read_files")}, MaxTurns: 2})
	if err != nil || result.State != OutcomeCompleted || result.Turns != 1 || result.ToolCalls != 2 || len(model.Requests()) != 1 || len(session.state.Messages) != 4 {
		t.Fatalf("result=%+v err=%v messages=%d", result, err, len(session.state.Messages))
	}
}

func TestPiGFailedProviderStopCannotComplete(t *testing.T) {
	for _, reason := range []chat.StopReason{chat.StopReasonError, chat.StopReasonAborted, chat.StopReasonSafety} {
		t.Run(string(reason), func(t *testing.T) {
			response := toolCallResponse("task_done", "{}", nil)
			response.Message.StopReason = reason
			client := &scriptedClient{responses: []*chat.LLMResponse{response}}
			result, err := runExecution(t.Context(), ExecutionSpec{ChatModel: client, Messages: []chat.AgentMessage{msg.Text("user", "review")}, MaxTurns: 1})
			if err == nil || result.State == OutcomeCompleted || result.ToolCalls != 0 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}
