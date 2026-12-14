package llm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	lite "github.com/voocel/litellm"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/console"
)

const (
	defaultRoutingCallTimeout = 180 * time.Second
	policyPriority            = "priority"
	policyRoundRobin          = "round-robin"
)

// NewRouter applies CCR selection, cooldown and failover policy to configured endpoints.
//
// +spec=`Routing preserves each candidate's configured model and shares one call deadline; default endpoint slices leave time for fallback`
// +link=component://docs/harness.md
func NewRouter(eps []ResolvedEndpoint, routing RoutingOptions) chat.ChatModel {
	if len(eps) == 1 {
		return NewModel(eps[0])
	}
	callTimeout := routing.CallTimeout
	if callTimeout <= 0 {
		callTimeout = defaultRoutingCallTimeout
	}
	attemptTimeout := routing.AttemptTimeout
	if attemptTimeout == 0 && len(eps) > 0 {
		attemptTimeout = callTimeout / time.Duration(len(eps))
	}
	routes := make([]route, 0, len(eps))
	for i, ep := range eps {
		client := NewModel(ep).(*configuredModel)
		if client.err != nil {
			return client
		}
		if client.model == nil {
			return &configuredModel{err: fmt.Errorf("llm routing endpoint %d requires a model", i+1)}
		}
		name := ep.Alias
		if name == "" {
			name = fmt.Sprintf("%s/%s#%d", ep.Protocol, ep.Model, i+1)
		}
		routes = append(routes, route{name: name, model: ep.Model, client: client.model})
	}

	if len(routes) == 0 {
		return &configuredModel{err: fmt.Errorf("no endpoints configured")}
	}
	return &configuredModel{model: &router{routes: routes, rr: routing.Policy == policyRoundRobin, timeout: callTimeout, attempt: attemptTimeout}}
}

type route struct {
	name, model string
	client      chat.ChatModel
	until       atomic.Int64
}
type router struct {
	routes           []route
	rr               bool
	next             atomic.Uint64
	timeout, attempt time.Duration
}
type routingError struct {
	Attempt chat.ModelAttempt
	cause   error
}

func (e *routingError) Error() string {
	return fmt.Sprintf("endpoint %s: %v", e.Attempt.Endpoint, e.cause)
}
func (e *routingError) Unwrap() error { return e.cause }
func (r *router) SupportsTools() bool { return true }
func (r *router) Generate(ctx context.Context, m []chat.Message, t []chat.ToolSpec, opts ...chat.CallOption) (*chat.LLMResponse, error) {
	return Call(ctx, r, chat.LLMRequest{Messages: m, Tools: t, Config: new(chat.ResolveCallConfig(opts))})
}
func (r *router) order() []*route {
	start := 0
	if r.rr {
		start = int((r.next.Add(1) - 1) % uint64(len(r.routes)))
	}
	var ready, waiting []*route
	now := time.Now().UnixNano()
	for i := range r.routes {
		ep := &r.routes[(start+i)%len(r.routes)]
		if ep.until.Load() > now {
			waiting = append(waiting, ep)
		} else {
			ready = append(ready, ep)
		}
	}
	return append(ready, waiting...)
}

// A published delta commits the stream to its endpoint. Never splice a second
// model's output onto a partial answer.
func (r *router) GenerateStream(parent context.Context, m []chat.Message, t []chat.ToolSpec, opts ...chat.CallOption) (<-chan chat.StreamEvent, error) {
	out := make(chan chat.StreamEvent, 1)
	order := r.order()
	go func() {
		defer close(out)
		ctx, cancel := context.WithTimeout(parent, r.timeout)
		defer cancel()
		for index, ep := range order {
			started := time.Now()
			attempt, stop := context.WithTimeout(ctx, r.attempt)
			event, published := ep.forward(attempt, m, t, opts, out)
			err := event.Err
			fact := chat.ModelAttempt{Index: index + 1, Model: ep.model, Endpoint: ep.name, Duration: time.Since(started), Usage: event.Message.Usage, Published: published}
			if err != nil {
				fact.ErrorKind = "provider"
				var api *lite.Error
				retry := false
				switch {
				case parent.Err() != nil:
					fact.TimeoutScope = "caller"
					err = parent.Err()
				case ctx.Err() != nil:
					fact.TimeoutScope = "routing"
					err = ctx.Err()
				case attempt.Err() != nil || errors.Is(err, context.DeadlineExceeded):
					fact.TimeoutScope = "attempt"
					retry = true
				case errors.As(err, &api):
					fact.ErrorKind = string(api.Type)
					retry = api.Temporary || api.StatusCode == 429 || api.StatusCode >= 500
					if retry {
						delay := api.RetryAfter
						if delay <= 0 {
							delay = 10 * time.Second
						}
						ep.until.Store(time.Now().Add(delay).UnixNano())
					}
				}
				if fact.TimeoutScope != "" {
					fact.ErrorKind = "timeout"
				}
				fact.WillFailover = retry && !published && index+1 < len(order) && ctx.Err() == nil
				fmt.Fprintf(console.Err(), "[llm-router] endpoint=%s attempt=%d duration=%s error=%s timeout_scope=%s failover=%t\n", fact.Endpoint, fact.Index, fact.Duration.Round(time.Millisecond), fact.ErrorKind, fact.TimeoutScope, fact.WillFailover)
			}
			stop()
			reportAttempt(parent, fact, err)
			if fact.WillFailover {
				continue
			}
			if err != nil {
				event.Err = &routingError{Attempt: fact, cause: err}
			}
			if event.Message.Metadata == nil {
				event.Message.Metadata = map[string]any{}
			}
			event.Message.Metadata["route_endpoint"] = ep.name
			select {
			case out <- event:
			case <-parent.Done():
			}
			return
		}
	}()
	return out, nil
}
func (ep *route) forward(ctx context.Context, m []chat.Message, t []chat.ToolSpec, opts []chat.CallOption, out chan<- chat.StreamEvent) (chat.StreamEvent, bool) {
	stream, err := ep.client.GenerateStream(ctx, m, t, opts...)
	published := false
	if err == nil {
		for ev := range stream {
			if ev.Type == chat.StreamEventDone || ev.Type == chat.StreamEventError {
				return ev, published
			}
			select {
			case out <- ev:
				published = true
			case <-ctx.Done():
				return chat.StreamEvent{Type: chat.StreamEventError, Err: ctx.Err()}, published
			}
		}
		err = ctx.Err()
		if err == nil {
			err = &chat.PartialStreamError{}
		}
	}
	return chat.StreamEvent{Type: chat.StreamEventError, Err: err}, published
}
