package transcript

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

type LLMResponse struct{ Message Message }
type CallOption func(*CallConfig)

func ResolveCallConfig(opts []CallOption) (c CallConfig) {
	for _, apply := range opts {
		apply(&c)
	}
	return
}
func WithMaxTokens(n int) CallOption { return func(c *CallConfig) { c.MaxTokens = n } }
func WithThinking(level ThinkingLevel) CallOption {
	return func(c *CallConfig) { c.ThinkingLevel = level }
}
func WithCallPromptCacheKey(key string) CallOption {
	return func(c *CallConfig) { c.PromptCacheKey = key }
}

const ResponseFormatJSONObject = "json_object"

type ModelExecuteFunc func(context.Context, ModelExecution) (ModelResult, error)
type ModelMiddleware func(context.Context, ModelExecution, ModelExecuteFunc) (ModelResult, error)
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

type PartialStreamError struct{ Partial Message }

func (*PartialStreamError) Error() string { return "model stream ended without a terminal event" }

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
func (x *ModelExecutor) Call(ctx context.Context, model ChatModel, call ModelExecution) (result ModelResult, err error) {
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
	invoke := func(ctx context.Context, c ModelExecution) (out ModelResult, err error) {
		req := c.Request
		emit(Event{Type: EventModelRequest, ModelRequest: &req})
		// A forwarding error can stop iteration before the provider finishes.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := model.GenerateStream(ctx, req.Messages, req.Tools, func(cfg *CallConfig) { *cfg = *req.Config })
		if err != nil {
			return out, err
		}
		if stream == nil {
			return out, fmt.Errorf("model returned no stream")
		}
		for event := range stream {
			if c.OnStream != nil && event.Native != nil {
				if err := c.OnStream(event.Native); err != nil {
					return out, err
				}
			}
			if event.Message.Role != "" || event.Message.Content != nil || event.Message.Usage != nil {
				out.Message = event.Message
			}
			switch event.Type {
			case StreamEventError:
				if event.Err == nil {
					event.Err = &PartialStreamError{Partial: out.Message}
				}
				return out, event.Err
			case StreamEventDone:
				if out.Message.StopReason == "" {
					out.Message.StopReason = event.StopReason
				}
				return out, event.Err
			default:
				if c.OnStream == nil || event.Native == nil {
					emit(Event{Type: EventModelStream, ModelStream: &event})
				}
			}
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, &PartialStreamError{Partial: out.Message}
	}
	for i := len(x.Middlewares) - 1; i >= 0; i-- {
		next, mw := invoke, x.Middlewares[i]
		invoke = func(ctx context.Context, c ModelExecution) (ModelResult, error) { return mw(ctx, c, next) }
	}
	return invoke(ctx, call)
}
