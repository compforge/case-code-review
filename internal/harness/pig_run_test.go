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
	"time"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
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
	// Bound the test if the outer PiG turn blocks its own provider queue.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := runExecution(ctx, ExecutionSpec{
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

// +case:id=pig_lane_steering,desc=`an interrupted reply is continued and a later provider request fails`,expect=`PiG admits the reminder once and the next Lane run sees the committed messages without a synthetic error response`
func TestPiGLaneOnlyRetainsAcceptedMessages(t *testing.T) {
	lane := &LoopSession{}
	defer lane.Close()
	partial := textResponse("partial-evidence")
	partial.Message.StopReason = chat.StopReasonLength
	partial.Message.Content[0].ProviderState = &chat.ProviderState{Provider: "fixture", Data: json.RawMessage(`{"signature":"opaque"}`)}
	failed := textResponse("failed-output")
	failed.Message.StopReason = chat.StopReasonError
	model := &scriptedClient{responses: []*chat.LLMResponse{partial, failed, textResponse("complete")}}
	spec := ExecutionSpec{LoopSession: lane, ChatModel: model, Messages: []chat.AgentMessage{chat.UserMsg("first task")}, MaxTurns: 3, NaturalCompletion: true}
	first, err := runExecution(t.Context(), spec)
	if err == nil || first.State != OutcomeLLMError || first.Turns != 1 {
		t.Fatalf("first result=%+v error=%v", first, err)
	}
	spec.Messages = []chat.AgentMessage{chat.UserMsg("next task")}
	next, err := runExecution(t.Context(), spec)
	if err != nil || next.State != OutcomeCompleted || next.Turns != 1 {
		t.Fatalf("next result=%+v error=%v", next, err)
	}
	requests := model.Requests()
	if len(requests) != 3 {
		t.Fatalf("got %d requests", len(requests))
	}
	for i, request := range requests[1:] {
		text := requestText(request)
		if len(request.Messages) != 3+i || strings.Count(text, "first task") != 1 || strings.Count(text, "Continue from where you stopped") != 1 || strings.Contains(text, "failed-output") {
			t.Fatalf("unexpected request %d: %s", i+2, text)
		}
		if state := request.Messages[1].Content[0].ProviderState; state == nil || string(state.Data) != `{"signature":"opaque"}` {
			t.Fatalf("lost provider state at request %d", i+2)
		}
	}
}

// +case:id=pig_compaction_exposure,desc=`the first projection deduplicates a file and triggers compaction`,expect=`the summary sees task, primary diff and raw history while the recorded conversation projection exposes only retained material`
func TestPiGCompactionPreservesAnchorsAndRecordsDispatchedContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rec := recording.New(t.TempDir(), "test", "test", recording.SessionOptions{})
	defer rec.Finalize()
	var body strings.Builder
	body.WriteString("File: a.go (Total lines: 100)\nIS_TRUNCATED: false\nLINE_RANGE: 1-100\n")
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&body, "%d|func Sample%d(){}\n", i, i)
	}
	file := msg.NewFile("a.go", 1, 100, 100, body.String())
	messages := []chat.AgentMessage{
		msg.FixedText("user", "verify the change"),
		msg.NewDiff([]string{"diff.go"}, "+required change").ConfigureReviewSource(nil),
		file, file,
	}
	tokens, err := chat.EstimateRequestTokens(chat.LLMRequest{Messages: chat.ToMessages(ProjectContext(messages, msg.Artifacts(messages), true))})
	if err != nil {
		t.Fatal(err)
	}
	model := &scriptedClient{responses: []*chat.LLMResponse{textResponse("condensed evidence"), textResponse("complete")}}
	result, err := runExecution(t.Context(), ExecutionSpec{
		ChatModel: model, Messages: messages, ContextWindow: tokens + tokens/10, FileDedupEnabled: true, MaxTurns: 1, NaturalCompletion: true,
		Session: rec, Scope: recording.Scope{ID: "unit-1"},
	})
	if err != nil || result.State != OutcomeCompleted {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("got %d calls", len(requests))
	}
	for i, wantCopies := range []int{2, 0} {
		text := requestText(requests[i])
		if !strings.Contains(text, "verify the change") || !strings.Contains(text, "+required change") || strings.Count(text, "func Sample1()") != wantCopies {
			t.Fatalf("wrong evidence in request %d: %.200s", i, text)
		}
	}
	if !strings.Contains(requestText(requests[1]), "condensed evidence") {
		t.Fatal("summary not committed")
	}
	rec.Finalize()
	records := readExecutionRecords(t, rec, "context_projected")
	if len(records) != 1 {
		t.Fatalf("got %d conversation projections", len(records))
	}
	costs, _ := records[0]["message_costs"].([]any)
	if len(costs) != len(requests[1].Messages) {
		t.Fatalf("projection does not match dispatched request: %v", costs)
	}
	for i, wire := range requests[1].Messages {
		cost := costs[i].(map[string]any)
		if fmt.Sprint(cost["estimated_tokens"]) != fmt.Sprint(chat.EstimateTokens(wire)) {
			t.Fatalf("message %d cost=%v", i, cost)
		}
	}
	items, _ := records[0]["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["kind"] != "diff" {
		t.Fatalf("recorded exposure differs from review request: %v", items)
	}
}

// +case=One PiG message per input keeps typed evidence independently addressable, including when the same File occurs twice.
func TestPiGIndependentMaterials(t *testing.T) {
	file := msg.NewFile("a.go", 1, 1, 1, "1|source")
	input := []chat.AgentMessage{chat.SystemMsg("sys"), msg.FixedText("user", "scope"), msg.NewDiff([]string{"a.go"}, "+source"), file, file}
	messages := reviewInputs(input)
	if len(messages) != len(input) {
		t.Fatalf("PiG messages=%d", len(messages))
	}
	for i, role := range []string{"ccr.system", "ccr.instruction", "ccr.diff", "ccr.file", "ccr.file"} {
		if messages[i].Custom["role"] != role || messages[i].Custom["messages"] != nil {
			t.Fatalf("message %d: %v", i, messages[i])
		}
	}
	if messages[3].Identity() == messages[4].Identity() {
		t.Fatal("repeated material has one occurrence")
	}
	r := piRun{}
	history := r.messages(messages)
	if len(history) != len(input) || history[3] != file || history[4] != file {
		t.Fatal("lost typed file identity")
	}
}

// +case=Projection excludes detached results and incomplete proposals, charges a multi-file catalog once and orders receipts by their calls.
func TestDispatchProjectionMatchesToolOrder(t *testing.T) {
	catalog := msg.NewFileContext([]msg.FileContextEntry{{Path: "a", View: msg.ViewReference}, {Path: "b", View: msg.ViewReference}})
	calls := chat.Message{Role: chat.RoleAssistant}
	for _, id := range []string{"first", "missing", "second"} {
		calls.Content = append(calls.Content, chat.ToolCallBlock(chat.ToolCall{ID: id, Name: "read"}))
	}
	result := func(id string) chat.AgentMessage { return chat.ToolResultMsg(id, json.RawMessage(id), false) }
	view := chat.RenderProjection([]chat.AgentMessage{result("orphan"), catalog, calls, result("second"), result("first")})
	if len(view.Costs) != 4 || len(view.Messages) != 4 || len(view.Items) != 2 || view.Items[0].MessageNo != 1 || view.Items[1].MessageNo != 1 || view.Costs[0].Kind != "file_context" {
		t.Fatalf("bad projection %+v", view)
	}
	if len(view.Messages[1].ToolCalls()) != 2 || view.Messages[2].Metadata["tool_call_id"] != "first" || view.Messages[3].Metadata["tool_call_id"] != "second" {
		t.Fatalf("unpaired receipts: %+v", view.Messages)
	}
}
