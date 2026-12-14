package llm

import (
	"context"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// Call dispatches the exact native request captured by the caller's recorder.
func Call(ctx context.Context, model chat.ChatModel, request chat.LLMRequest) (*chat.LLMResponse, error) {
	executor := chat.NewModelExecutor(chat.ModelExecutorConfig{})
	result, err := executor.Call(ctx, model, chat.ModelExecution{
		Execution: chat.Execution{ID: "model-1", Kind: chat.ExecutionKindModel, Attempt: 1}, Request: request,
	})
	if err != nil && result.Message.Role == "" && len(result.Message.Content) == 0 && result.Message.Usage == nil {
		return nil, err
	}
	return &result, err
}

type attemptObserverKey struct{}
type attemptObserver func(context.Context, chat.ModelAttempt, error)

// ObserveAttempts adds a call-local consumer. The router reports each attempted endpoint once.
func ObserveAttempts(ctx context.Context, observe func(context.Context, chat.ModelAttempt, error)) context.Context {
	previous, _ := ctx.Value(attemptObserverKey{}).(attemptObserver)
	return context.WithValue(ctx, attemptObserverKey{}, attemptObserver(func(ctx context.Context, fact chat.ModelAttempt, err error) {
		if previous != nil {
			previous(ctx, fact, err)
		}
		observe(ctx, fact, err)
	}))
}
func reportAttempt(ctx context.Context, fact chat.ModelAttempt, err error) {
	chat.ReportAttempt(ctx, fact, err)
	if observe, ok := ctx.Value(attemptObserverKey{}).(attemptObserver); ok {
		observe(ctx, fact, err)
	}
}

func ResponseModel(response *chat.LLMResponse) string {
	if response == nil {
		return ""
	}
	if response.Message.Usage != nil && response.Message.Usage.Model != "" {
		return response.Message.Usage.Model
	}
	name, _ := response.Message.Metadata["model"].(string)
	return name
}
func ResponseAlias(response *chat.LLMResponse) string {
	if response == nil {
		return ""
	}
	name, _ := response.Message.Metadata["route_endpoint"].(string)
	return name
}
