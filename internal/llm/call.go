package llm

import (
	"context"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// Call dispatches the exact native request captured by the caller's recorder.
func Call(ctx context.Context, model chat.ChatModel, request chat.LLMRequest) (*chat.LLMResponse, error) {
	executor := chat.NewModelExecutor(chat.ModelExecutorConfig{Middlewares: []chat.ModelMiddleware{ModelRequestMiddleware}})
	result, err := executor.Call(ctx, model, chat.ModelExecution{
		Execution: chat.Execution{ID: "model-1", Kind: chat.ExecutionKindModel, Attempt: 1}, Request: request,
	})
	if err != nil && result.Message.Role == "" && len(result.Message.Content) == 0 && result.Message.Usage == nil {
		return nil, err
	}
	return &chat.LLMResponse{Message: result.Message}, err
}

// CompletionStream adapts an aggregate-only model or test fixture to ChatModel.
// A failed completion may still carry partial content and reported usage.
func CompletionStream(ctx context.Context, generate func() (*chat.LLMResponse, error)) (<-chan chat.StreamEvent, error) {
	events := make(chan chat.StreamEvent, 1)
	go func() {
		defer close(events)
		response, err := generate()
		event := chat.StreamEvent{Type: chat.StreamEventDone}
		if response != nil {
			event.Message = response.Message
			event.StopReason = response.Message.StopReason
		}
		if err != nil {
			event.Type = chat.StreamEventError
			event.Err = err
		}
		// The single buffered terminal event must survive cancellation so the
		// loop can distinguish deadline recovery from a broken stream.
		events <- event
	}()
	return events, nil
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
