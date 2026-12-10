package harness

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/compforge/agentgo"
	agentcontext "github.com/compforge/agentgo/context"
	"github.com/qiankunli/case-code-review/internal/recording/operation"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
)

func TestContextBudgetFailureStopsBeforeModel(t *testing.T) {
	manager := newContextManager(ExecutionSpec{ContextWindow: 100, FileEvictEnabled: true}, &scriptedClient{})
	input := []agentgo.AgentMessage{msg.FixedText("user", strings.Repeat("required task constraints ", 200))}
	projection, err := manager.Compact(t.Context(), agentgo.CompactInput{Messages: input}, agentgo.CompactReasonThreshold)
	if !errors.Is(err, compactor.ErrBudget) || projection.Changed {
		t.Fatalf("budget failure = %v, committed=%v", err, projection.Changed)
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
