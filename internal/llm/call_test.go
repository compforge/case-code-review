package llm

import (
	"context"
	"errors"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +case:id=canceled_completion_terminal,desc=`completion returns after its deadline`,expect=`the loop receives the original error and partial response rather than an empty stream`
func TestCallRetainsCanceledResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	response := &chat.LLMResponse{Message: chat.Message{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.TextBlock("partial")}, Usage: &chat.Usage{Output: 3}, StopReason: chat.StopReasonLength}}
	got, err := Call(ctx, budgetTestClient(func(context.Context, chat.LLMRequest) (*chat.LLMResponse, error) {
		return response, context.DeadlineExceeded
	}), chat.LLMRequest{})
	if !errors.Is(err, context.DeadlineExceeded) || got == nil || got.Message.TextContent() != "partial" || got.Message.Usage.Output != 3 || got.Message.StopReason != chat.StopReasonLength {
		t.Fatalf("partial response lost: %+v, err=%v", got, err)
	}
}

// +case:id=routed_attempt_budget,desc=`a failed attempt reports usage before a successful fallback`,expect=`all reported usage is charged once without charging the final response twice`
func TestBudgetChargesEachReportedAttemptOnce(t *testing.T) {
	client := NewBudgetModel(budgetTestClient(func(ctx context.Context, _ chat.LLMRequest) (*chat.LLMResponse, error) {
		reportAttempt(ctx, chat.ModelAttempt{Index: 1, Usage: &chat.Usage{Input: 4, CacheRead: 2, CacheWrite: 3, Output: 1}}, errors.New("partial failure"))
		response := &chat.LLMResponse{Message: chat.Message{Usage: &chat.Usage{Input: 5, Output: 2}}}
		reportAttempt(ctx, chat.ModelAttempt{Index: 2, Usage: response.Message.Usage}, nil)
		return response, nil
	}), 15, nil)
	observed := 0
	ctx := ObserveAttempts(t.Context(), func(context.Context, chat.ModelAttempt, error) { observed++ })
	if _, err := client.Generate(ctx, chat.LLMRequest{}, nil); err != nil {
		t.Fatal(err)
	}
	if client.Used() != 15 || observed != 2 {
		t.Fatalf("used=%d observed=%d", client.Used(), observed)
	}
	if _, err := client.Generate(ctx, chat.LLMRequest{}, nil); !errors.Is(err, ErrTokenBudget) {
		t.Fatalf("budget error=%v", err)
	}
}

func TestBudgetDoesNotInventMissingAttemptUsage(t *testing.T) {
	client := NewBudgetModel(budgetTestClient(func(ctx context.Context, _ chat.LLMRequest) (*chat.LLMResponse, error) {
		reportAttempt(ctx, chat.ModelAttempt{Index: 1}, context.DeadlineExceeded)
		return nil, context.DeadlineExceeded
	}), 20, nil)
	_, err := client.Generate(t.Context(), chat.LLMRequest{}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || client.Used() != 0 {
		t.Fatalf("used=%d error=%v", client.Used(), err)
	}
}
