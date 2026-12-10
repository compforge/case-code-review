package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/compforge/agentgo"
	agentcontext "github.com/compforge/agentgo/context"
	"github.com/qiankunli/case-code-review/internal/recording/operation"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
)

func TestContextBudgetFailureStopsBeforeModel(t *testing.T) {
	manager := newContextManager(ExecutionSpec{ContextWindow: 100, FileEvictEnabled: true}, &scriptedClient{})
	input := []agentgo.AgentMessage{msg.FixedText("user", strings.Repeat("required task constraints ", 200))}
	projection, err := manager.Compact(t.Context(), agentgo.CompactInput{Messages: input}, agentgo.CompactReasonThreshold)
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
		Messages: []agentgo.AgentMessage{msg.FixedText("user", strings.Repeat("required task constraints ", 200))},
		Session:  history, Scope: recording.Scope{ID: "unit-1"},
	})
	if err != nil || result.State != OutcomeTruncated || !strings.Contains(result.Reason, agentgo.ErrContextBudgetExceeded.Error()) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(model.Requests()) != 0 || history.LLMFailures() != 0 {
		t.Fatalf("oversized request counted as dispatched: %d requests, %d failures", len(model.Requests()), history.LLMFailures())
	}
}

type overlappingSummaryModel struct {
	scriptedClient
	started  chan struct{}
	canceled chan struct{}
}

func (m *overlappingSummaryModel) GenerateStream(ctx context.Context, messages []agentgo.Message, tools []agentgo.ToolSpec, options ...agentgo.CallOption) (<-chan agentgo.StreamEvent, error) {
	execution, _ := agentgo.ExecutionFromContext(ctx)
	if execution.ParentID != "" {
		close(m.started)
		<-ctx.Done()
		close(m.canceled)
		return nil, ctx.Err()
	}
	select {
	case <-m.started:
		return m.scriptedClient.GenerateStream(ctx, messages, tools, options...)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// +case:id=background_summary_overlaps_review,desc=`a request crosses the soft threshold while the summary provider is blocked`,expect=`the conversation completes and the run cancels the summary before closing its records`
func TestExecutionOverlapsBackgroundSummaryWithConversation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	history := recording.New(t.TempDir(), "test", "test", recording.SessionOptions{})
	defer history.Finalize()
	messages := []agentgo.AgentMessage{msg.FixedText("user", "review")}
	for range 7 {
		messages = append(messages, msg.Text("user", strings.Repeat("review evidence and reasoning ", 30)))
	}
	input, err := agentgo.EstimateRequestTokens(agentgo.LLMRequest{Messages: agentgo.ToMessages(ProjectContext(messages, nil, false))})
	if err != nil {
		t.Fatal(err)
	}
	model := &overlappingSummaryModel{started: make(chan struct{}), canceled: make(chan struct{})}
	model.responses = []*agentgo.LLMResponse{textResponse("review complete")}
	result, err := runExecution(ctx, ExecutionSpec{
		ChatModel: model, ContextWindow: input + input/10, MaxTurns: 1, NaturalCompletion: true,
		Messages: messages, Session: history, Scope: recording.Scope{ID: "unit-1"},
	})
	if err != nil || result.State != OutcomeCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	select {
	case <-model.canceled:
	default:
		t.Fatal("background model call still active after the execution returned")
	}
	if requests := model.Requests(); len(requests) != 1 || !strings.Contains(requestText(requests[0]), "review evidence and reasoning") {
		t.Fatalf("conversation did not use its existing context while summary ran: %d requests", len(requests))
	}
	if history.LLMFailures() != 0 {
		t.Fatalf("canceled background call counted as a failure: %d", history.LLMFailures())
	}
	history.Finalize()
	counts := map[string]int{}
	for _, record := range readExecutionRecords(t, history, "llm_request") {
		key, _ := record["taskType"].(string)
		counts[key]++
	}
	if counts[string(recording.MemoryCompressionTask)] != 1 || counts[string(recording.MainTask)] != 1 {
		t.Fatalf("recorded requests by task type: %v", counts)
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
	_, err := manager.Compact(ctx, agentgo.CompactInput{Messages: []agentgo.AgentMessage{msg.FixedText("user", "review the file"), msg.NewFile("example.go", 1, 200, 200, strings.Repeat("1|source line\n", 200))}}, agentgo.CompactReasonThreshold)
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
		Messages []agentgo.Message `json:"messages"`
		Result   msg.LLMToolResult `json:"result"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	input := msg.Wrap(fixture.Messages)
	latest := -1
	for i, message := range input {
		if wire, ok := message.(agentgo.Message); ok && i == 1 && wire.Role == agentgo.RoleUser {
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
	before := agentcontext.EstimateTotal(input)
	policy := newContextCompactor(ExecutionSpec{FileEvictEnabled: true}, &scriptedClient{responses: []*agentgo.LLMResponse{{Message: agentgo.Message{Role: agentgo.RoleAssistant, Content: []agentgo.ContentBlock{agentgo.TextBlock("<summary>older evidence</summary>")}}}}}, before, before/5)
	change, err := policy.Compact(t.Context(), agentgo.CompactInput{Messages: input}, agentgo.CompactReasonThreshold)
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
		Messages: []agentgo.AgentMessage{msg.FixedText("user", strings.Repeat("required constraints ", 200))},
		ToolDefs: []llm.ToolDef{toolDef("task_done")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.State != OutcomeTruncated || !strings.Contains(result.Reason, "context compaction") || len(client.Requests()) != 0 {
		t.Fatalf("state=%s reason=%s model_calls=%d", result.State, result.Reason, len(client.Requests()))
	}
}
