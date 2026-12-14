package unitreview

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/board"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/unit"
)

func TestRecordUsageCountsCachedPromptOnce(t *testing.T) {
	var e Executor
	e.RecordUsage(&chat.Usage{Input: 2, CacheRead: 3, CacheWrite: 4, Output: 1})
	e.RecordUsage(&chat.Usage{CacheRead: 9, Output: 1})
	if e.TotalInputTokens() != 18 || e.TotalTokensUsed() != 20 ||
		e.TotalCacheReadTokens() != 12 || e.TotalCacheWriteTokens() != 4 {
		t.Fatalf("review prompt=%d total=%d read=%d write=%d", e.TotalInputTokens(),
			e.TotalTokensUsed(), e.TotalCacheReadTokens(), e.TotalCacheWriteTokens())
	}
}

func TestAttachToolResultPreservesSuccessfulRepositorySnapshots(t *testing.T) {
	readResult := func(path string) string {
		return tool.EncodeFileReadResults([]string{"File: " + path + " (Total lines: 1)\nIS_TRUNCATED: false\nLINE_RANGE: 1-1\n1|x"})
	}
	reviewUnit := unit.UnitOf(unit.Fragment{Path: "target.go"})
	AttachToolResult(&reviewUnit, tool.FileRead.Name(), []byte(`{"reads":[{"file_path":"a.go"}]}`), readResult("a.go"))
	snapshots := reviewUnit.Review().FileSnapshots
	if len(snapshots) != 1 || snapshots[0].Path != "a.go" || snapshots[0].Kind != unit.CurrentSnapshot || snapshots[0].Content == "" {
		t.Fatalf("snapshots = %+v", snapshots)
	}
}

// +case:id=r1_script_evidence,desc=`a script reads preloaded and unseen source`,expect=`only its return enters the model context and a later direct read still receives unseen source`
func TestUnitCodeModeReadsSourceAndReturnsSelectedEvidence(t *testing.T) {
	read := func(path, body string) string {
		return "File: " + path + " (Total lines: 1)\nIS_TRUNCATED: false\nLINE_RANGE: 1-1\n1|" + body
	}
	preloaded := read("a.go", "first")
	hidden := read("b.go", "second")
	registry := tool.NewRegistry()
	registry.Register(tool.NewBuiltin(tool.FileRead, func(_ context.Context, args map[string]any) (string, error) {
		requests, err := tool.ParseFileReadRequests(args)
		if err != nil {
			return "", err
		}
		results := make([]string, len(requests))
		for i, request := range requests {
			if request.FilePath == "a.go" {
				results[i] = preloaded
			} else {
				results[i] = hidden
			}
		}
		return tool.EncodeFileReadResults(results), nil
	}))
	registry.Freeze()
	script := `const text = await tools.read_files({reads:[{file_path:"a.go"}, {file_path:"b.go"}]});
return {verified: text.includes("1|first") && text.includes("1|second"), grants: Object.keys(tools)};`
	args, err := json.Marshal(map[string]string{"script": script})
	if err != nil {
		t.Fatal(err)
	}
	client := &unitScriptedClient{responses: []*chat.LLMResponse{
		unitToolResponse("script", "codemode", string(args), "", 0),
		unitToolResponse("direct", "read_files", `{"reads":[{"file_path":"b.go"}]}`, "", 0),
		unitTextResponse("Finished"),
	}}
	executor := NewExecutor(ExecutorConfig{
		ChatModel: client, Tools: registry, ToolDefs: []llm.ToolDef{unitToolDef("read_files"), unitToolDef("read_diffs")},
		FileDedup: true, MaxTurns: 8, MaxTokens: 10000,
	}, nil, nil)
	if err := executor.OpenCodeMode(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer executor.CloseCodeMode(context.Background())
	outcome, err := executor.Run(t.Context(), []chat.AgentMessage{
		msg.Text("user", "review"), msg.NewFile("a.go", 1, 1, 1, preloaded),
	}, recording.Scope{ID: "unit-1", Paths: []string{"a.go"}}, nil, time.Time{})
	if err != nil || outcome.State != "completed" {
		t.Fatalf("outcome=%+v err=%v", outcome, err)
	}
	if len(client.requests) != 3 {
		t.Fatalf("model requests=%d", len(client.requests))
	}
	var toolResults []string
	for _, message := range client.requests[1] {
		if message.Role == chat.RoleUser && strings.Contains(message.TextContent(), "b.go lines") {
			t.Fatalf("nested read marked visible: %s", message.TextContent())
		}
		if message.Role == chat.RoleTool {
			toolResults = append(toolResults, message.TextContent())
		}
	}
	if len(toolResults) != 1 {
		t.Fatalf("script tool results=%v", toolResults)
	}
	var evidence struct {
		Verified bool
		Grants   []string
	}
	if err := json.Unmarshal([]byte(toolResults[0]), &evidence); err != nil || !evidence.Verified ||
		len(evidence.Grants) != 1 || evidence.Grants[0] != "read_files" {
		t.Fatalf("script evidence=%s err=%v", toolResults[0], err)
	}
	last := client.requests[2]
	if !slices.ContainsFunc(last, func(m chat.Message) bool {
		return m.Role == chat.RoleTool && m.Metadata["tool_call_id"] == "direct" && strings.Contains(m.TextContent(), "1|second")
	}) {
		t.Fatalf("direct read after hidden script read: %v", last)
	}
	if counts := executor.ToolCalls(); counts["codemode"] != 1 || counts["read_files"] != 2 {
		t.Fatalf("tool counts=%v", counts)
	}
}

func TestUnitExecutorRunsHarnessAndAggregatesFacts(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(tool.NewBuiltin(tool.Named("echo"), func(_ context.Context, args map[string]any) (string, error) {
		return "echo:" + args["value"].(string), nil
	}))
	registry.Freeze()
	client := &unitScriptedClient{responses: []*chat.LLMResponse{
		unitToolResponse("call-1", "echo", `{"value":"ok"}`, "route-a", 7),
		unitToolResponse("call-2", "submit_hypothesis", `{"path":"a.go","content":"issue","existing_code":"x","trigger":"input","impact":"failure","change_attribution":"changed here","evidence":["a.go:1"],"uncertainty":"","category":"bug","severity":"high"}`, "route-a", 3),
		unitTextResponse("No material lead remains."),
	}}
	t.Setenv("HOME", t.TempDir())
	history := recording.New(t.TempDir(), "test", "test", recording.SessionOptions{})
	defer history.Finalize()
	executor := NewExecutor(ExecutorConfig{
		ChatModel: client,
		Model:     "review-model",
		Tools:     registry,
		ToolDefs: []llm.ToolDef{
			unitToolDef("echo"),
		},
		Session:   history,
		MaxTurns:  10,
		MaxTokens: 1_000,
	}, &HypothesisHook{}, nil)

	outcome, err := executor.Run(context.Background(), []chat.AgentMessage{
		msg.Text("user", "review"),
	}, recording.Scope{ID: "unit-1", Kind: "unit", Paths: []string{"a.go"}}, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.State != "completed" {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if executor.TotalTokensUsed() != 10 {
		t.Fatalf("total tokens = %d, want 10", executor.TotalTokensUsed())
	}
	if got := executor.ToolCalls(); got["echo"] != 1 || got["submit_hypothesis"] != 1 {
		t.Fatalf("unexpected tool counts: %v", got)
	}
	if got := executor.ModelsUsed(); got["route-a"] != 2 {
		t.Fatalf("unexpected model counts: %v", got)
	}
	if records := recordedRequests(t, history); len(records) != 3 {
		t.Fatalf("main task records = %d, want 3", len(records))
	}
}

func TestUnitExecutorSubmitsHypothesesIncrementally(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(tool.NewBuiltin(tool.Named("echo"), func(context.Context, map[string]any) (string, error) {
		return "next lead checked", nil
	}))
	registry.Freeze()
	client := &unitScriptedClient{responses: []*chat.LLMResponse{
		unitToolResponse("submit-1", "submit_hypothesis", `{"path":"a.go","content":"first issue","existing_code":"x","trigger":"first trigger","impact":"first failure","change_attribution":"changed here","evidence":["a.go:1"],"uncertainty":"","category":"bug","severity":"high"}`, "route-a", 1),
		unitToolResponse("check-2", "echo", `{}`, "route-a", 1),
		unitToolResponse("submit-3", "submit_hypothesis", `{"path":"a.go","content":"second issue","existing_code":"y","trigger":"second trigger","impact":"second failure","change_attribution":"changed here","evidence":["a.go:2"],"uncertainty":"","category":"bug","severity":"medium"}`, "route-a", 1),
		unitTextResponse("No material lead remains."),
	}}
	var hypotheses []Hypothesis
	hook := &HypothesisHook{OnResolved: func(h Hypothesis) { hypotheses = append(hypotheses, h) }}
	executor := NewExecutor(ExecutorConfig{
		ChatModel: client,
		Tools:     registry,
		ToolDefs:  []llm.ToolDef{unitToolDef("echo")},
		MaxTurns:  10,
		MaxTokens: 1_000,
		Session:   &recording.Review{Scopes: make(map[string]*recording.ReviewScope)},
	}, hook, nil)

	outcome, err := executor.Run(context.Background(), []chat.AgentMessage{
		msg.Text("user", "review"),
	}, recording.Scope{ID: "unit-1", Kind: "unit", Paths: []string{"a.go"}}, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.State != "completed" || len(hypotheses) != 2 {
		t.Fatalf("outcome=%+v hypotheses=%+v", outcome, hypotheses)
	}
	if hypotheses[0].Content != "first issue" || hypotheses[1].Content != "second issue" {
		t.Fatalf("incremental hypotheses = %+v", hypotheses)
	}
}

func TestUnitExecutorCompletesSimpleReviewImmediately(t *testing.T) {
	client := &unitScriptedClient{responses: []*chat.LLMResponse{
		unitTextResponse("The supplied diff has no material defect mechanism."),
	}}
	t.Setenv("HOME", t.TempDir())
	history := recording.New(t.TempDir(), "test", "test", recording.SessionOptions{})
	defer history.Finalize()
	executor := NewExecutor(ExecutorConfig{
		ChatModel: client,
		MaxTurns:  10,
		MaxTokens: 1_000,
		Session:   history,
	}, &HypothesisHook{}, nil)

	outcome, err := executor.Run(context.Background(), []chat.AgentMessage{
		msg.Text("user", "review"),
	}, recording.Scope{ID: "unit-1", Kind: "unit", Paths: []string{"a.go"}}, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	records := recordedRequests(t, history)
	if outcome.State != "completed" || len(records) != 1 {
		t.Fatalf("outcome=%+v records=%d", outcome, len(records))
	}
}

func TestUnitExecutorReturnsIncompleteOutcome(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(tool.NewBuiltin(tool.Named("echo"), func(context.Context, map[string]any) (string, error) {
		return "ok", nil
	}))
	registry.Freeze()
	client := &unitScriptedClient{responses: []*chat.LLMResponse{
		unitToolResponse("call-1", "echo", `{}`, "", 0),
	}}
	executor := NewExecutor(ExecutorConfig{
		ChatModel: client,
		Tools:     registry,
		ToolDefs: []llm.ToolDef{
			unitToolDef("echo"),
		},
		MaxTurns: 1,
		// Isolate the tool-round limit from context pressure, including the tool schemas.
		MaxTokens:           16_000,
		MaxCompletionTokens: 1_000,
		Session:             &recording.Review{Scopes: make(map[string]*recording.ReviewScope)},
	}, nil, nil)

	outcome, err := executor.Run(context.Background(), []chat.AgentMessage{
		msg.Text("user", "review"),
	}, recording.Scope{ID: "unit-1", Paths: []string{"a.go"}}, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.State != "truncated" || outcome.Reason != "tool-round budget exhausted" {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if warnings := executor.Warnings(); len(warnings) != 0 {
		t.Fatalf("R1 duplicated the pipeline terminal warning: %+v", warnings)
	}
}

func TestUnitExecutorAdaptsBoardWithoutExposingItToHarness(t *testing.T) {
	sharedBoard := board.New()
	sharedBoard.Register("unit-1", board.Interest{Paths: map[string]bool{"a.go": true}})
	sharedBoard.Publish(board.Bulletin{
		From: "unit-2", Turn: 1, Level: board.LevelConfirmed,
		Paths: []string{"a.go"}, Text: "peer read the caller",
	})
	client := &unitScriptedClient{responses: []*chat.LLMResponse{
		unitToolResponse("call-1", "post_bulletin", `{"text":"check the callee","paths":["a.go"]}`, "", 0),
		unitTextResponse("No material lead remains."),
	}}
	executor := NewExecutor(ExecutorConfig{
		ChatModel: client,
		ToolDefs: []llm.ToolDef{
			unitToolDef("post_bulletin"),
		},
		PostBulletin:        true,
		MaxTurns:            3,
		MaxTokens:           16_000,
		MaxCompletionTokens: 1_000,
		Session:             &recording.Review{Scopes: make(map[string]*recording.ReviewScope)},
	}, &HypothesisHook{}, sharedBoard)

	outcome, err := executor.Run(context.Background(), []chat.AgentMessage{
		msg.Text("user", "review"),
	}, recording.Scope{ID: "unit-1", Paths: []string{"a.go"}}, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.BoardPulled != 1 || outcome.BoardInjectedTokens == 0 || outcome.BoardPosted != 1 {
		t.Fatalf("unexpected board outcome: %+v", outcome)
	}

	var foundOwnPost bool
	for _, post := range sharedBoard.Posted() {
		if post.From == "unit-1" && post.Text == "check the callee" {
			foundOwnPost = true
		}
	}
	if !foundOwnPost {
		t.Fatal("post_bulletin was not adapted into a Runner-owned board post")
	}
}

func TestUnitExecutionDoesNotPublishHypothesisAsConfirmedFact(t *testing.T) {
	sharedBoard := board.New()
	run := &unitExecution{
		executor: &Executor{board: sharedBoard},
		scope:    recording.Scope{ID: "chain", Paths: []string{"a.go", "b.go"}},
		turn:     2,
	}
	run.publishToolFact(SubmitHypothesis.Name(), []byte(`{}`))
	if posts := sharedBoard.Posted(); len(posts) != 0 {
		t.Fatalf("an unassessed hypothesis must not become a confirmed board fact: %+v", posts)
	}
}

type unitScriptedClient struct {
	mu        sync.Mutex
	responses []*chat.LLMResponse
	requests  [][]chat.Message
}

func (c *unitScriptedClient) Generate(ctx context.Context, request chat.LLMRequest, progress chat.ModelProgress) (*chat.LLMResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, request.Messages)
	if len(c.responses) == 0 {
		return nil, fmt.Errorf("unexpected model request after scripted responses were exhausted")
	}
	response := c.responses[0]
	c.responses = c.responses[1:]
	return response, nil
}

func unitToolDef(name string) llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name: name,
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

func unitToolResponse(id, name, arguments, alias string, totalTokens int64) *chat.LLMResponse {
	return &chat.LLMResponse{Message: chat.Message{Role: chat.RoleAssistant, Content: append([]chat.ContentBlock{}, chat.ToolCallBlock(chat.ToolCall{ID: id, Name: name, Args: json.RawMessage(arguments)})), StopReason: chat.StopReason(
		"tool_calls",
	), Usage: &chat.Usage{Input: int(totalTokens), TotalTokens: int(totalTokens)}, Metadata: map[string]any{"model": "served-model",
		"route_endpoint": alias,
	}}}
}

func unitTextResponse(text string) *chat.LLMResponse {
	return &chat.LLMResponse{Message: chat.Message{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.TextBlock(text)}, StopReason: chat.StopReason(
		"stop",
	)}}
}

func recordedRequests(t *testing.T, review *recording.Review) []map[string]any {
	t.Helper()
	review.Finalize()
	path, err := review.TranscriptPath()
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := recording.ReadReview(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	for _, r := range transcript.Records {
		if r["type"] == "llm_request" {
			records = append(records, r)
		}
	}
	return records
}
