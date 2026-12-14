package harness

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/compforge/agentgo"
	agentcontext "github.com/compforge/agentgo/context"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
)

type contextCompactorFunc func(context.Context, agentgo.CompactInput, agentgo.CompactReason) (*agentgo.HistoryReplacement, error)

func (f contextCompactorFunc) Compact(ctx context.Context, input agentgo.CompactInput, reason agentgo.CompactReason) (*agentgo.HistoryReplacement, error) {
	return f(ctx, input, reason)
}

func TestContextSyncKeepsActualRequestCoverage(t *testing.T) {
	file := msg.NewFile("pkg/a.go", 1, 3, 3, "File: pkg/a.go (Total lines: 3)\n1|package a\n2|\n3|func A() {}\n")
	baseline := []agentgo.AgentMessage{agentgo.UserMsg("review"), file}
	manager := newContextManager(ExecutionSpec{FileDedupEnabled: true}, nil)
	manager.Sync(baseline)
	// A recovery view can omit raw baseline evidence. Only content sent to the
	// model may suppress read_files, including after its response is accepted.
	if _, err := manager.Project(t.Context(), agentgo.ProjectInput{Messages: baseline[:1]}); err != nil {
		t.Fatal(err)
	}
	if got := manager.Snapshot(); got.TranscriptMessages != 2 || got.ActiveMessages != 2 {
		t.Fatalf("transform replaced baseline: %+v", got)
	}
	manager.Sync(append(baseline, agentgo.Message{Role: agentgo.RoleAssistant}))
	if _, covered := manager.coveredFileRead(tool.FileReadRequest{FilePath: "pkg/a.go"}); covered {
		t.Fatal("raw baseline suppressed a legitimate reread")
	}
	request := agentgo.Execution{Kind: agentgo.ExecutionKindModel, ID: "model-1", Attempt: 1}
	_, err := manager.Project(agentgo.ContextWithExecution(t.Context(), request), agentgo.ProjectInput{Messages: baseline})
	if err != nil {
		t.Fatal(err)
	}
	if _, covered := manager.coveredFileRead(tool.FileReadRequest{FilePath: "pkg/a.go"}); covered {
		t.Fatal("speculative projection published coverage")
	}
	manager.observeRequest(request)
	manager.Sync(append(baseline, agentgo.Message{Role: agentgo.RoleAssistant}))
	if _, covered := manager.coveredFileRead(tool.FileReadRequest{FilePath: "pkg/a.go"}); !covered {
		t.Fatal("accepting a response lost actual request coverage")
	}
}

func TestContextCompactionUsesProjectedBudgetAndRawSource(t *testing.T) {
	body := strings.Repeat("document evidence ", 100)
	messages := []agentgo.AgentMessage{newMaterialTestMessage("first", "", "", body), newMaterialTestMessage("second", "", "", body)}
	projected := ProjectContext(messages, msg.Artifacts(messages), true)
	baselineTokens, viewTokens := agentcontext.EstimateTotal(messages), agentcontext.EstimateTotal(projected)
	if viewTokens >= baselineTokens {
		t.Fatal("fixture did not reduce duplicate material")
	}
	window := ((baselineTokens + viewTokens) / 2) * 5 / 4
	manager := newContextManager(ExecutionSpec{ContextWindow: window, FileDedupEnabled: true}, nil)
	calls := 0
	manager.engine = agentcontext.NewEngine(agentcontext.EngineConfig{ContextWindow: window, ReserveTokens: max(window/5, 1), Compactor: contextCompactorFunc(func(_ context.Context, input agentgo.CompactInput, _ agentgo.CompactReason) (*agentgo.HistoryReplacement, error) {
		calls++
		if len(input.Messages) != 2 || !strings.Contains(input.Messages[1].TextContent(), body) {
			t.Error("request-local reference entered compaction")
		}
		return nil, nil
	})})
	if _, err := manager.Compact(t.Context(), agentgo.CompactInput{Messages: messages}, agentgo.CompactReasonThreshold); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("missing history compaction")
	}
	if _, err := manager.Compact(t.Context(), agentgo.CompactInput{Messages: messages, RequestTokens: &viewTokens}, agentgo.CompactReasonThreshold); err != nil || calls != 1 {
		t.Fatalf("projected request fits: calls=%d error=%v", calls, err)
	}
}

func TestZoneCompactionReceivesStagedArtifactsAndPublishesAcceptedEvent(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "failed"}[fail], func(t *testing.T) {
			failure := errors.New("archive failed")
			calls, compactEvents := 0, 0
			client := &scriptedClient{responses: []*agentgo.LLMResponse{textResponse("ready")}}
			session := &LoopSession{state: agentgo.AgentState{Artifacts: []agentgo.Artifact{testMaterialArtifact("retained")}}}
			defer session.Close()
			execution, err := NewExecution(ExecutionSpec{
				ChatModel: client, LoopSession: session, ContextWindow: 400, NaturalCompletion: true, MaxTurns: 1,
				Messages: []agentgo.AgentMessage{msg.FixedText("user", "review"), msg.Text("user", strings.Repeat("source evidence ", 600))},
				Events: EventSinkFunc(func(ev ExecutionEvent) {
					if ev.Type == EventContextCompacted {
						compactEvents++
						if !ev.Compaction.Committed {
							t.Error("event reports unaccepted compaction")
						}
					}
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			stage := contextCompactorFunc(func(_ context.Context, input agentgo.CompactInput, _ agentgo.CompactReason) (*agentgo.HistoryReplacement, error) {
				calls++
				if _, ok := input.Artifacts.GetArtifact("test:retained"); !ok {
					t.Error("zone stage lost artifacts")
				}
				if err := input.Artifacts.AddArtifact(testMaterialArtifact("archive"), false); err != nil {
					return nil, err
				}
				if fail {
					return nil, failure
				}
				return &agentgo.HistoryReplacement{Start: 1, End: 2, Messages: []agentgo.AgentMessage{agentgo.UserMsg("archived")}}, nil
			})
			execution.contextManager.engine = agentcontext.NewEngine(agentcontext.EngineConfig{ContextWindow: 400, ReserveTokens: 80, Compactor: stage})
			_, err = execution.Run(t.Context())
			if calls != 1 {
				t.Fatalf("compactions=%d", calls)
			}
			artifacts := msg.NewMaterialSet(session.state.Artifacts)
			_, accepted := artifacts.GetArtifact("test:archive")
			if fail {
				if !errors.Is(err, failure) || len(client.Requests()) != 0 || compactEvents != 0 || accepted {
					t.Fatalf("failed preparation leaked: err=%v requests=%d events=%d accepted=%t", err, len(client.Requests()), compactEvents, accepted)
				}
				return
			}
			if err != nil || len(client.Requests()) != 1 || compactEvents != 1 || !accepted || !strings.Contains(requestText(client.Requests()[0]), "archived") {
				t.Fatalf("err=%v requests=%d events=%d accepted=%t", err, len(client.Requests()), compactEvents, accepted)
			}
		})
	}
}
