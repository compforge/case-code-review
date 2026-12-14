package harness

import (
	"context"
	"testing"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
)

func TestWrapUpConditionsAreIndependentAndReminderIsOnce(t *testing.T) {
	for _, test := range []struct {
		name           string
		turn, maxTurns int
		deadline       time.Duration
		budget         int64
		want           bool
	}{
		{name: "investigating", turn: 2, maxTurns: 30, deadline: 5 * time.Minute},
		{name: "investigation turns", turn: 13, maxTurns: 30, want: true},
		{name: "hard turn reserve", turn: 29, maxTurns: 30, want: true},
		{name: "deadline", turn: 2, maxTurns: 30, deadline: 30 * time.Second, want: true},
		{name: "token reserve", turn: 2, maxTurns: 30, budget: 100, want: true},
		{name: "unlimited", turn: 2, maxTurns: 30, budget: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			if test.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.deadline)
				defer cancel()
			}
			controller := newTurnController(ExecutionSpec{
				ChatModel: llm.NewBudgetModel(&scriptedClient{}, test.budget, nil),
				MaxTurns:  test.maxTurns, WrapUpAfterTurns: 12, WrapUpPrompt: "wrap up",
			})
			turn := chat.BeforeTurnContext{TurnIndex: test.turn, Context: chat.AgentContext{Messages: []chat.AgentMessage{msg.Text("user", "review")}}}
			messages, err := controller.BeforeTurn(ctx, turn)
			if err != nil || (len(messages) > 0) != test.want {
				t.Fatalf("messages=%v err=%v", messages, err)
			}
			messages, err = controller.BeforeTurn(ctx, turn)
			if test.want && (err != nil || len(messages) != 0) {
				t.Fatalf("repeated reminder: %v err=%v", messages, err)
			}
		})
	}
}

// +case=Changing the cache split of a 10000-token prompt cannot shorten the investigation.
// +link=component://docs/harness.md
func TestWrapUpForecastIgnoresCacheSplit(t *testing.T) {
	var wantInvestigation, wantWrapUp int64
	for i, usage := range []chat.Usage{
		{Input: 10000},
		{Input: 2000, CacheRead: 8000},
		{CacheRead: 10000},
		{Input: 1000, CacheRead: 8000, CacheWrite: 1000},
	} {
		c := newTurnController(ExecutionSpec{
			ChatModel: llm.NewBudgetModel(&scriptedClient{}, 40000, nil),
			MaxTurns:  30, MaxTokens: 20000, WrapUpPrompt: "finish",
		})
		response := chat.Message{
			Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.TextBlock("ok")},
			StopReason: chat.StopReasonStop, Usage: &usage,
		}
		history := []chat.AgentMessage{response}
		investigation, wrapUp := c.forecast(history)
		t.Logf("input=%d read=%d write=%d forecast=%d", usage.Input, usage.CacheRead, usage.CacheWrite, investigation+wrapUp)
		if i == 0 {
			wantInvestigation, wantWrapUp = investigation, wrapUp
		}
		if investigation != wantInvestigation || wrapUp != wantWrapUp || c.shouldWrapUp(t.Context(), 2, history) {
			t.Fatalf("usage=%+v forecast=%d+%d want %d+%d without early wrap-up", usage, investigation, wrapUp, wantInvestigation, wantWrapUp)
		}
	}
}

func TestWrapUpForecastUsesUsageThenCompactedBaseline(t *testing.T) {
	controller := newTurnController(ExecutionSpec{MaxTokens: 20000, WrapUpPrompt: "finish", ToolDefs: []llm.ToolDef{toolDef("read_files")}})
	response, err := normalizeResponse(toolCallResponse("read_files", `{}`, &chat.Usage{Input: 30000, Output: 8000}), nil)
	if err != nil {
		t.Fatal(err)
	}
	controller.observeUsage(&chat.Usage{Output: 8000})
	controller.observeUsage(&chat.Usage{Output: 10})
	investigation, wrapUp := controller.forecast([]chat.AgentMessage{response})
	if investigation < 38000 || wrapUp < 46000 {
		t.Fatalf("forecast ignored recent usage: %d/%d", investigation, wrapUp)
	}
	compactedInvestigation, compactedWrapUp := controller.forecast([]chat.AgentMessage{msg.Text("user", "short committed summary")})
	if compactedInvestigation >= investigation || compactedWrapUp >= wrapUp {
		t.Fatalf("compact did not refresh estimate: %d/%d", compactedInvestigation, compactedWrapUp)
	}
	if compactedInvestigation < 8000 {
		t.Fatal("recent short reply erased output reserve")
	}
	controller.observeUsage(&chat.Usage{Output: 10})
	controller.observeUsage(&chat.Usage{Output: 10})
	decayed, _ := controller.forecast([]chat.AgentMessage{msg.Text("user", "short committed summary")})
	if decayed >= compactedInvestigation || decayed < wrapUpOutputFloor {
		t.Fatalf("recent output window/floor failed: %d", decayed)
	}
}
