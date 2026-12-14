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
func (e *endpoint) GenerateStream(ctx context.Context, msgs []chat.Message, tools []chat.ToolSpec, opts ...chat.CallOption) (<-chan chat.StreamEvent, error) {
	transcript, options, err := e.request(msgs, tools, chat.ResolveCallConfig(opts))
	if err != nil {
		return nil, err
	}
	stream, err := e.provider.Stream(ai.WithFailureResponse(ctx), transcript, options)
	if err != nil {
		return nil, err
	}
	events := make(chan chat.StreamEvent, 1)
	go func() {
		defer close(events)
		// PiG can repair incomplete arguments. Keep the original bytes for
		// CCR's tool validation and recording, including truncated replies.
		arguments := map[int]json.RawMessage{}
		// An endpoint can start a response and fail before producing output.
		// Hold the opening frames until a delta or successful completion
		// commits this endpoint, so a retry cannot start the same turn twice.
		var opening []chat.StreamEvent
		published := false
		for observation, event := range stream.ObservePublishedEvents(ctx) {
			out := chat.StreamEvent{Type: chat.StreamEventType(event.EventType())}
			switch ev := event.(type) {
			case ai.TextDeltaEvent:
				out.Delta = ev.Delta
			case ai.ThinkingDeltaEvent:
				out.Delta = ev.Delta
			case ai.ToolCallDeltaEvent:
				arguments[ev.ContentIndex] = append(arguments[ev.ContentIndex], ev.Delta...)
				out = chat.StreamEvent{Type: "tool_delta", Delta: ev.Delta}
			case ai.DoneEvent:
				out = e.terminal(ev.Message, arguments, nil)
			case ai.ErrorEvent:
				out = e.terminal(ev.Error, arguments, streamFailure(ctx, ev.Error))
			default:
				if !published {
					out.Native = event
					opening = append(opening, out)
					continue
				}
			}
			out.Native = event
			if !published && out.Err == nil {
				for _, frame := range opening {
					if !sendFrame(ctx, observation, events, frame) {
						return
					}
				}
				opening = nil
				published = true
			}
			if !sendFrame(ctx, observation, events, out) {
				return
			}
		}
	}()
	return events, nil
}

// A full CCR channel must not hold the PiG continuation queue while
// the agent is waiting for its next tick on the same queue.
func sendFrame(ctx context.Context, observation *ai.StreamObservation, events chan<- chat.StreamEvent, frame chat.StreamEvent) bool {
	select {
	case events <- frame:
		return true
	default:
	}
	return observation.Await(func() error {
		select {
		case events <- frame:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}) == nil
}

func (e *endpoint) terminal(response *ai.AssistantMessage, arguments map[int]json.RawMessage, err error) chat.StreamEvent {
	m, conversionErr := e.providerMessage(response, arguments)
	if err == nil {
		err = conversionErr
	}
	event := chat.StreamEvent{Type: chat.StreamEventDone, Message: m, StopReason: m.StopReason, Err: err}
	if err != nil {
		event.Type = chat.StreamEventError
	}
	return event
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
