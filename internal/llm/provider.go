package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Pi-in-Go/PiG/ai"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

type endpoint struct {
	provider ai.Provider
	api      ai.API
	client   *http.Client
	cfg      ModelConfig
}

// +spec=`PiG owns provider streaming. Only CCR may retry, and only before any output reaches the caller.`
// +link=component://docs/harness.md
func (e *endpoint) Generate(ctx context.Context, request chat.LLMRequest, progress chat.ModelProgress) (*chat.LLMResponse, error) {
	var cfg chat.CallConfig
	if request.Config != nil {
		cfg = *request.Config
	}
	transcript, options, err := e.request(request.Messages, request.Tools, cfg)
	if err != nil {
		return nil, err
	}
	// Stop the transport if the consumer rejects a live event.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := e.provider.Stream(ai.WithFailureResponse(ctx), transcript, options)
	if err != nil {
		return nil, err
	}

	// PiG can repair incomplete arguments. Keep the original bytes so a
	// recovered object cannot authorize execution of a truncated call.
	arguments := map[int]json.RawMessage{}
	// Hold opening frames until a delta or successful completion commits
	// the endpoint. A rejected attempt must not start a second assistant.
	var opening []ai.AssistantMessageEvent
	started := false
	for _, event := range stream.ObservePublishedEvents(ctx) {
		switch ev := event.(type) {
		case ai.ErrorEvent:
			return e.terminal(ev.Error, arguments, event, streamFailure(ctx, ev.Error))
		case ai.ToolCallDeltaEvent:
			arguments[ev.ContentIndex] = append(arguments[ev.ContentIndex], ev.Delta...)
		case ai.TextDeltaEvent, ai.ThinkingDeltaEvent, ai.DoneEvent:
		default:
			if !started {
				if progress != nil {
					opening = append(opening, event)
				}
				continue
			}
		}
		if !started {
			for _, frame := range opening {
				if err := progress(frame); err != nil {
					return nil, err
				}
			}
			opening = nil
			started = true
		}
		if done, ok := event.(ai.DoneEvent); ok {
			return e.terminal(done.Message, arguments, event, nil)
		}
		if progress != nil {
			if err := progress(event); err != nil {
				return nil, err
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("model stream ended without a terminal event")
}

func (e *endpoint) terminal(message *ai.AssistantMessage, arguments map[int]json.RawMessage, event ai.AssistantMessageEvent, err error) (*chat.LLMResponse, error) {
	m, conversionErr := e.providerMessage(message, arguments)
	if err == nil {
		err = conversionErr
	}
	return &chat.LLMResponse{Message: m, Terminal: event}, err
}

// Retain only routing facts. Provider response headers can contain secrets.
type providerError struct {
	kind       string
	message    string
	retryable  bool
	retryAfter time.Duration
}

func (err *providerError) Error() string { return err.message }

func streamFailure(ctx context.Context, m *ai.AssistantMessage) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if m.StopReason == ai.StopReasonAborted {
		return context.Canceled
	}
	err := &providerError{kind: "provider", message: m.ErrorMessage}
	if err.message == "" {
		err.message = fmt.Sprintf("provider stopped with reason %s", m.StopReason)
	}
	if chat.IsContextOverflow(err) {
		err.kind = "context_overflow"
		return err
	}
	if f := m.FailureResponse; f != nil && f.Status != 0 {
		switch f.Status {
		case http.StatusTooManyRequests:
			err.kind = "rate_limit"
		case http.StatusRequestTimeout:
			err.kind = "timeout"
		case http.StatusUnauthorized, http.StatusForbidden:
			err.kind = "auth"
		case http.StatusBadRequest:
			err.kind = "invalid_request"
		}
		err.retryable = f.Status == http.StatusRequestTimeout || f.Status == http.StatusTooManyRequests || f.Status >= 500
		if value := f.Headers["retry-after"]; value != "" {
			if seconds, parseErr := strconv.Atoi(value); parseErr == nil {
				err.retryAfter = time.Duration(seconds) * time.Second
			} else if until, parseErr := http.ParseTime(value); parseErr == nil {
				err.retryAfter = time.Until(until)
			}
		}
	} else {
		err.retryable = ai.IsRetryableAssistantError(*m)
	}
	return err
}
