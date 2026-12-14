package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/qiankunli/case-code-review/internal/recording/operation"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
	memory "github.com/qiankunli/case-code-review/internal/transcript/memory"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
)

func TestContextBudgetFailureStopsBeforeModel(t *testing.T) {
	manager := newContextManager(ExecutionSpec{ContextWindow: 100, FileEvictEnabled: true}, &scriptedClient{})
	input := []chat.AgentMessage{msg.FixedText("user", strings.Repeat("required task constraints ", 200))}
	projection, err := manager.Compact(t.Context(), chat.CompactInput{Messages: input}, chat.CompactReasonThreshold)
	if !errors.Is(err, compactor.ErrBudget) || projection.Changed {
		t.Fatalf("budget failure = %v, committed=%v", err, projection.Changed)
	}
}

func TestExecutionRejectsOversizedProtectedContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	history := recording.New(t.TempDir(), "test", "test", recording.SessionOptions{})
	defer history.Finalize()
	model := &scriptedClient{}
	result, err := runExecution(t.Context(), ExecutionSpec{
		ChatModel: model, ContextWindow: 100, MaxTokens: 1000, MaxTurns: 1,
		Messages: []chat.AgentMessage{msg.FixedText("user", strings.Repeat("required task constraints ", 200))},
		Session:  history, Scope: recording.Scope{ID: "unit-1"},
	})
	if err != nil || result.State != OutcomeTruncated || !strings.Contains(result.Reason, chat.ErrContextBudgetExceeded.Error()) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(model.Requests()) != 0 || history.LLMFailures() != 0 {
		t.Fatalf("oversized request counted as dispatched: %d requests, %d failures", len(model.Requests()), history.LLMFailures())
	}
}

// +case:id=threshold_summary_before_review,desc=`the projected request reaches the compaction threshold`,expect=`the review waits for the summary and uses the accepted history, or the original input if summarization fails within budget`
func TestExecutionCompactsBeforeConversation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	messages := []chat.AgentMessage{msg.FixedText("user", "review the main diff")}
	for range 7 {
		messages = append(messages, msg.Text("user", strings.Repeat("review evidence and reasoning ", 30)))
	}
	input, err := chat.EstimateRequestTokens(chat.LLMRequest{Messages: chat.ToMessages(ProjectContext(messages, nil, false))})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, summary, want, absent string
	}{
		{"accepted", "condensed evidence", "condensed evidence", "review evidence and reasoning"},
		{"invalid summary", "   ", "review evidence and reasoning", "condensed evidence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := recording.New(t.TempDir(), "test", "test", recording.SessionOptions{})
			defer history.Finalize()
			model := &scriptedClient{responses: []*chat.LLMResponse{textResponse(tc.summary), textResponse("review complete")}}
			result, err := runExecution(t.Context(), ExecutionSpec{
				ChatModel: model, ContextWindow: input + input/10, MaxTurns: 1, NaturalCompletion: true,
				Messages: messages, Session: history, Scope: recording.Scope{ID: "unit-1"},
			})
			if err != nil || result.State != OutcomeCompleted {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			requests := model.Requests()
			if len(requests) != 2 || !strings.Contains(requestText(requests[0]), "Summarize only") {
				t.Fatalf("expected summary then review, got %d calls", len(requests))
			}
			review := requestText(requests[1])
			if !strings.Contains(review, "review the main diff") || !strings.Contains(review, tc.want) || strings.Contains(review, tc.absent) {
				t.Fatalf("unexpected review context: %.200s", review)
			}
			history.Finalize()
			records := readExecutionRecords(t, history, "llm_request")
			if len(records) != 2 || records[0]["taskType"] != string(recording.MemoryCompressionTask) || records[1]["taskType"] != string(recording.MainTask) {
				t.Fatalf("expected separate summary and review records, got %d", len(records))
			}
		})
	}
}

type overflowClient struct {
	scriptedClient
	reviews []string
}

func (m *overflowClient) GenerateStream(ctx context.Context, messages []chat.Message, tools []chat.ToolSpec, opts ...chat.CallOption) (<-chan chat.StreamEvent, error) {
	execution, _ := chat.ExecutionFromContext(ctx)
	if execution.ParentID != "" {
		return m.scriptedClient.GenerateStream(ctx, messages, tools, opts...)
	}
	m.reviews = append(m.reviews, requestText(chat.LLMRequest{Messages: messages}))
	return nil, errors.New("context_length_exceeded")
}

// +case:id=overflow_one_retry,desc=`the provider rejects both the original and compressed request`,expect=`compress once and report the second overflow without retrying again`
func TestProviderOverflowRetriesOnceWithSummary(t *testing.T) {
	model := &overflowClient{scriptedClient: scriptedClient{responses: []*chat.LLMResponse{textResponse("short summary")}}}
	result, err := runExecution(t.Context(), ExecutionSpec{
		ChatModel: model, ContextWindow: 10000, MaxTurns: 1, NaturalCompletion: true,
		Messages: []chat.AgentMessage{msg.FixedText("user", "review the diff"), msg.Text("user", strings.Repeat("earlier evidence ", 100))},
	})
	if err == nil || !chat.IsContextOverflow(err) || result.State != OutcomeLLMError {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(model.Requests()) != 1 || len(model.reviews) != 2 || !strings.Contains(model.reviews[0], "earlier evidence") || !strings.Contains(model.reviews[1], "short summary") {
		t.Fatalf("got %d summaries and %d review attempts", len(model.Requests()), len(model.reviews))
	}
}

func TestContextZoneReportUsesTimeline(t *testing.T) {
	id := t.Name()
	defer operation.Release(id)
	if err := operation.Start(id, "compaction"); err != nil {
		t.Fatal(err)
	}
	ctx := operation.NewContext(t.Context(), operation.Ref{ReviewID: id})
	manager := newContextManager(ExecutionSpec{ContextWindow: 400, FileEvictEnabled: true}, &scriptedClient{})
	_, err := manager.Compact(ctx, chat.CompactInput{Messages: []chat.AgentMessage{msg.FixedText("user", "review the file"), msg.NewFile("example.go", 1, 200, 200, strings.Repeat("1|source line\n", 200))}}, chat.CompactReasonThreshold)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := operation.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"context.zones", "fixed", "active", "history", "tokens_target", "tokens_after", "strategies", "target_met"} {
		if !strings.Contains(string(encoded), key) {
			t.Fatalf("missing %s in timeline", key)
		}
	}
}

// TestContextCompactionReplay is an opt-in deterministic replay of a captured
// request with its latest raw tool result restored. The fixture stays in ignored
// eval/data: it is a local transform comparison, not a reconstructed full run.
func TestContextCompactionReplay(t *testing.T) {
	path := os.Getenv("CCR_CONTEXT_REPLAY")
	if path == "" {
		t.Skip("set CCR_CONTEXT_REPLAY to a local captured-input fixture")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Messages []chat.Message    `json:"messages"`
		Result   msg.LLMToolResult `json:"result"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	input := msg.Wrap(fixture.Messages)
	latest := -1
	for i, message := range input {
		if wire, ok := message.(chat.Message); ok && i == 1 && wire.Role == chat.RoleUser {
			input[i] = msg.Instruction{Message: wire}
		}
		if fixture.Messages[i].Metadata["tool_call_id"] == fixture.Result.ToolCallID {
			input[i], latest = msg.FromLLM(fixture.Result), i
		}
	}
	if latest < 0 {
		t.Fatal("raw tool result not found in captured request")
	}
	input, _ = normalizeContextMessages(input)
	before := memory.EstimateTotal(input)
	policy := newContextCompactor(ExecutionSpec{FileEvictEnabled: true}, &scriptedClient{responses: []*chat.LLMResponse{{Message: chat.Message{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.TextBlock("<summary>older evidence</summary>")}}}}}, before, before/5)
	change, err := policy.Compact(t.Context(), chat.CompactInput{Messages: input}, chat.CompactReasonThreshold)
	if err != nil {
		t.Fatal(err)
	}
	if change != nil && change.End > latest {
		t.Fatal("fresh result entered replacement")
	}
	view, err := change.Apply(input)
	if err != nil {
		t.Fatal(err)
	}
	if view[len(view)-(len(input)-latest)].TextContent() != input[latest].TextContent() {
		t.Fatal("fresh result changed")
	}

}

func TestExecutionReportsContextBudgetAsTruncated(t *testing.T) {
	client := &scriptedClient{}
	result, err := runExecution(t.Context(), ExecutionSpec{
		ChatModel: client, ContextWindow: 100, MaxTurns: 2,
		Messages: []chat.AgentMessage{msg.FixedText("user", strings.Repeat("required constraints ", 200))},
		ToolDefs: []llm.ToolDef{toolDef("task_done")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.State != OutcomeTruncated || !strings.Contains(result.Reason, "context compaction") || len(client.Requests()) != 0 {
		t.Fatalf("state=%s reason=%s model_calls=%d", result.State, result.Reason, len(client.Requests()))
	}
}
