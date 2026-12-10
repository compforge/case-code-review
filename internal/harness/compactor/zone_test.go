package compactor

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/compforge/agentgo"
	agentcontext "github.com/compforge/agentgo/context"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
)

func file(name string) *msg.File {
	return msg.NewFile(name, 1, 100, 100, strings.Repeat("1|meaningful source evidence\n", 100))
}

func round(ids ...string) []agentgo.AgentMessage {
	call := agentgo.Message{Role: agentgo.RoleAssistant}
	var results []agentgo.AgentMessage
	for _, id := range ids {
		call.Content = append(call.Content, agentgo.ToolCallBlock(agentgo.ToolCall{ID: id, Name: "read_files", Args: []byte(`{"file_path":"example.go"}`)}))
		result := agentgo.ToolResultMsg(id, []byte(strings.Repeat("new evidence ", 300)), false)
		results = append(results, result)
	}
	return append([]agentgo.AgentMessage{call}, results...)
}

func TestPartitionProtectsWholeRoundsAndKeepsAnchorsInPlace(t *testing.T) {
	first, latest := round("old"), round("new-a", "new-b")
	anchor := msg.FixedText("user", "next hypothesis")
	input := []agentgo.AgentMessage{agentgo.SystemMsg("instructions"), file("preload.go")}
	input = append(input, first...)
	input = append(input, anchor, file("next.go"))
	input = append(input, latest...)
	input = append(input, agentgo.UserMsg("finish now"))
	parts := partition(input, 1)
	if !reflect.DeepEqual(agentgo.ToMessages(flatten(parts)), agentgo.ToMessages(input)) {
		t.Fatal("partition reordered messages")
	}
	if got := parts[len(parts)-1]; got.zone != active || len(got.messages) != len(latest)+1 {
		t.Fatalf("active segment = %+v", got)
	}
	if len(parts) != 5 || parts[2].zone != fixed {
		t.Fatalf("fixed anchor lost: %+v", parts)
	}
	if start := activeStart(input, agentcontext.EstimateTotal(input)); start != 2 {
		t.Fatalf("expanded active starts at %d", start)
	}
	if start := activeStart(input[:2], 1000); start != 2 {
		t.Fatal("initial sources were protected as a tool round")
	}
}

type summaryModel struct {
	stopReason agentgo.StopReason
	calls      int
	fail       bool
}

func (m *summaryModel) Generate(_ context.Context, messages []agentgo.Message, _ []agentgo.ToolSpec, _ ...agentgo.CallOption) (*agentgo.LLMResponse, error) {
	m.calls++
	if m.fail {
		return nil, errors.New("summary failed")
	}
	return &agentgo.LLMResponse{Message: agentgo.Message{Role: agentgo.RoleAssistant, StopReason: m.stopReason, Content: []agentgo.ContentBlock{agentgo.TextBlock("<summary>Confirmed evidence: older source checked.</summary>")}}}, nil
}
func (m *summaryModel) GenerateStream(ctx context.Context, messages []agentgo.Message, tools []agentgo.ToolSpec, opts ...agentgo.CallOption) (<-chan agentgo.StreamEvent, error) {
	response, err := m.Generate(ctx, messages, tools, opts...)
	if err != nil {
		return nil, err
	}
	ch := make(chan agentgo.StreamEvent, 1)
	ch <- agentgo.StreamEvent{Type: agentgo.StreamEventDone, Message: response.Message}
	close(ch)
	return ch, nil
}
func (*summaryModel) SupportsTools() bool { return false }

func TestZoneCompactorPreservesTaskAndRecentParallelRound(t *testing.T) {
	task := msg.FixedText("user", "review this change")
	old := round("old-a", "old-b")
	recent := round("new-a", "new-b")
	input := append([]agentgo.AgentMessage{task}, old...)
	input = append(input, recent...)
	model := &summaryModel{}
	policy := ZoneCompactor{KeepRecentTokens: 1, Summary: agentcontext.NewSummaryCompactor(agentcontext.FullSummaryConfig{Model: model, KeepRecentTokens: 1})}
	prefixBuilt := false
	change, err := policy.Compact(t.Context(), agentgo.CompactInput{Messages: input, BuildRequest: func(_ context.Context, prefix []agentgo.AgentMessage) (agentgo.LLMRequest, error) {
		prefixBuilt = true
		if !reflect.DeepEqual(prefix, input[:1+len(old)]) {
			t.Fatal("checkpoint request omitted task or included the protected tail")
		}
		return agentgo.LLMRequest{Messages: agentgo.ToMessages(prefix)}, nil
	}}, agentgo.CompactReasonThreshold)
	if !prefixBuilt {
		t.Fatal("checkpoint bypassed the conversation request builder")
	}
	if err != nil || change == nil || change.Start != 1 || change.End != 1+len(old) || !change.Summarized {
		t.Fatalf("change=%+v err=%v", change, err)
	}
	view, err := change.Apply(input)
	if err != nil || !reflect.DeepEqual(view[0], task) || !reflect.DeepEqual(view[2:], recent) {
		t.Fatal("changed protected history", err)
	}
	if !reflect.DeepEqual(view[1].(agentcontext.ContextSummary).RawMessages, old) {
		t.Fatal("lost raw tool evidence")
	}
}

func TestZoneCompactorRejectsOrphanedToolResults(t *testing.T) {
	c := ZoneCompactor{}
	_, err := c.Compact(t.Context(), agentgo.CompactInput{Messages: []agentgo.AgentMessage{agentgo.ToolResultMsg("missing", []byte("evidence"), false)}}, agentgo.CompactReasonManual)
	if err == nil {
		t.Fatal("accepted orphan tool result")
	}
}

func TestPartitionMovesSupersededTaskIntoHistory(t *testing.T) {
	old := msg.FixedText("user", "completed hypothesis")
	current := msg.FixedText("user", "current hypothesis")
	input := []agentgo.AgentMessage{agentgo.SystemMsg("rules"), old, file("old.go"), current, file("current.go")}
	input = append(input, round("fresh")...)
	parts := partition(input, 1)
	if parts[1].zone != history || !reflect.DeepEqual(parts[1].messages[0], old) {
		t.Fatal("completed task stayed pinned")
	}
	if parts[2].zone != fixed || !reflect.DeepEqual(parts[2].messages[0], current) {
		t.Fatal("current task was not pinned")
	}
}

func TestPrimaryDiffProtectionFollowsTaskLifetime(t *testing.T) {
	oldDiff := msg.NewDiff([]string{"old.go"}, "old changes").ConfigureReviewSource(nil)
	newDiff := msg.NewDiff([]string{"new.go"}, "new changes").ConfigureReviewSource(nil)
	input := []agentgo.AgentMessage{msg.FixedText("user", "old task"), oldDiff, msg.FixedText("user", "new task"), newDiff, file("context.go")}
	parts := partition(input, 1)
	for _, part := range parts {
		for _, m := range part.messages {
			if m == oldDiff && part.zone != history {
				t.Fatal("completed diff remained protected")
			}
			if m == newDiff && part.zone != fixed {
				t.Fatal("primary diff entered history")
			}
		}
	}
}
