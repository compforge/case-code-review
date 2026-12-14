package transcript

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const ResponseFormatJSONObject = "json_object"

type ModelExecuteFunc func(context.Context, ModelExecution) (LLMResponse, error)
type ModelMiddleware func(context.Context, ModelExecution, ModelExecuteFunc) (LLMResponse, error)
type ToolExecuteFunc func(context.Context, ToolExecution) (ToolResult, error)
type ToolMiddleware func(context.Context, ToolExecution, ToolExecuteFunc) (ToolResult, error)

type coordinate struct{}

func ContextWithExecution(ctx context.Context, id Execution) context.Context {
	return context.WithValue(ctx, coordinate{}, id)
}
func ExecutionFromContext(ctx context.Context) (Execution, bool) {
	v, ok := ctx.Value(coordinate{}).(Execution)
	return v, ok
}
func (e Execution) WithAttempt(i int) Execution { e.Attempt = i; return e }

var ErrOutputTruncated = errors.New("model output truncated")
var ErrContextBudgetExceeded = errors.New("context budget exceeded")

func IsContextOverflow(err error) bool {
	s := strings.ToLower(err.Error())
	for _, marker := range []string{"context_length_exceeded", "maximum context length", "context window exceeded", "prompt is too long", "input is too long", "context overflow"} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

type ModelExecutor struct{ ModelExecutorConfig }

func NewModelExecutor(cfg ModelExecutorConfig) *ModelExecutor { return &ModelExecutor{cfg} }

type attemptKey struct{}

func ReportAttempt(ctx context.Context, fact ModelAttempt, err error) {
	if emit, ok := ctx.Value(attemptKey{}).(func(ModelAttempt, error)); ok {
		emit(fact, err)
	}
}

// Call records one model invocation, including any partial response. Auxiliary
// requests use the same middleware as a PiG conversational turn.
func (x *ModelExecutor) Call(ctx context.Context, model ChatModel, call ModelExecution) (result LLMResponse, err error) {
	cfg := CallConfig{}
	if call.Request.Config != nil {
		cfg = *call.Request.Config
	}
	call.Request.Config = &cfg
	ctx = ContextWithExecution(ctx, call.Execution)
	emit := func(e Event) {
		if x.OnEvent == nil {
			return
		}
		e.Timestamp = time.Now()
		e.Execution = &call.Execution
		e.TurnIndex = call.TurnIndex
		x.OnEvent(e)
	}
	emit(Event{Type: EventModelExecStart})
	defer func() {
		settings := &ModelCallSettings{MaxTokens: cfg.MaxTokens, ThinkingLevel: cfg.ThinkingLevel, ThinkingBudget: cfg.ThinkingBudget}
		emit(Event{Type: EventModelExecEnd, ModelCall: settings, Message: result.Message, Err: err})
	}()
	ctx = context.WithValue(ctx, attemptKey{}, func(a ModelAttempt, err error) { emit(Event{Type: EventModelAttempt, ModelAttempt: &a, Err: err}) })
	invoke := func(ctx context.Context, c ModelExecution) (out LLMResponse, err error) {
		req := c.Request
		emit(Event{Type: EventModelRequest, ModelRequest: &req})
		response, err := model.Generate(ctx, req, c.OnProgress)
		if response == nil {
			if err == nil {
				err = fmt.Errorf("model returned no response")
			}
			return out, err
		}
		return *response, err
	}
	for i := len(x.Middlewares) - 1; i >= 0; i-- {
		next, mw := invoke, x.Middlewares[i]
		invoke = func(ctx context.Context, c ModelExecution) (LLMResponse, error) { return mw(ctx, c, next) }
	}
	return invoke(ctx, call)
}
