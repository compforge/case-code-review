package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	pi "github.com/Pi-in-Go/PiG/agent"
	"github.com/Pi-in-Go/PiG/ai"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +spec=`Only the selected conversation attempt streams to PiG. Publish its terminal event after recording usage and validating the original tool arguments.`
// +link=component://docs/harness.md
type turnStream struct {
	output    *ai.AssistantMessageEventStream
	published bool
}

func (s *turnStream) forward(event ai.AssistantMessageEvent) error {
	s.published = true
	return s.output.Push(event)
}

func (r *piRun) stream(ctx context.Context, _ *ai.Model, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	messages := transcript.Messages()
	if len(messages) < len(r.prepared.Messages) {
		return nil, fmt.Errorf("PiG lost projected messages: got %d, expected %d", len(messages), len(r.prepared.Messages))
	}
	if r.specs == nil {
		for _, schema := range ai.GetCurrentTools(messages) {
			r.specs = append(r.specs, chat.ToolSpec{Name: schema.Name, Description: schema.Description, Parameters: schema.Parameters})
		}
	}
	// Tool declarations precede the conversation and travel as request.Tools.
	native := messages[len(messages)-len(r.prepared.Messages):]
	// Return the open stream immediately. The provider and agent share a
	// continuation queue, so waiting here would block provider delivery.
	s := &turnStream{output: ai.NewAssistantMessageEventStream()}
	r.streams.Go(func() {
		result, err := r.request(ctx, s, native)
		if err == nil {
			r.response = result.Message
			r.usage.Add(r.response.Usage)
			err = s.complete(result, r.spec.Model)
		}
		if err != nil {
			// PiG serializes errors as assistant messages. Keep the Go cause for
			// deadline recovery and the final review outcome.
			r.streamErr = err
			s.fail(result.Terminal, err)
		}
	})
	return s.output, nil
}

func (s *turnStream) fail(terminal ai.AssistantMessageEvent, err error) {
	if failure, ok := terminal.(ai.ErrorEvent); ok {
		_ = s.output.Push(failure)
		return
	}
	reason := ai.StopReasonError
	if errors.Is(err, context.Canceled) {
		reason = ai.StopReasonAborted
	}
	_ = s.output.Push(ai.ErrorEvent{Reason: reason, Error: &ai.AssistantMessage{StopReason: reason, ErrorMessage: err.Error(), Timestamp: time.Now().UnixMilli()}})
}

func (s *turnStream) complete(result chat.LLMResponse, model string) error {
	message := result.Message
	switch message.StopReason {
	case chat.StopReasonError, chat.StopReasonAborted, chat.StopReasonSafety:
		return fmt.Errorf("model stopped without completing the turn: %s", message.StopReason)
	}
	done, ok := result.Terminal.(ai.DoneEvent)
	if !ok {
		return s.output.Push(aggregateReply(message, model))
	}
	// Keep PiG's original assistant and its metadata unless CCR normalized
	// tool arguments. Do not mutate a message already observed by the provider.
	calls := message.ToolCalls()
	if len(calls) > 0 {
		original := done.Message
		next := 0
		for i, block := range original.Content {
			call, ok := block.(ai.ToolCall)
			if !ok {
				continue
			}
			if next >= len(calls) || calls[next].ID != call.ID || calls[next].Name != call.Name {
				return fmt.Errorf("unexpected PiG tool call %q", call.ID)
			}
			raw := calls[next]
			next++
			encoded, err := call.ArgumentsJSON()
			if err != nil {
				return err
			}
			if !raw.ArgsInvalid && bytes.Equal(encoded, raw.Args) {
				continue
			}
			if done.Message == original {
				adjusted := *original
				adjusted.Content = slices.Clone(original.Content)
				done.Message = &adjusted
			}
			if raw.ArgsInvalid {
				call.Arguments = nil
				call.ArgumentsError = "expected a JSON object for " + call.Name
			} else {
				call.SetFinalArguments(string(raw.Args))
			}
			done.Message.Content[i] = call
		}
		if next != len(calls) {
			return fmt.Errorf("expected %d PiG tool calls, got %d", len(calls), next)
		}
	}
	return s.output.Push(done)
}

// Aggregate-only ChatModels have no provider events to forward.
func aggregateReply(message chat.Message, model string) ai.DoneEvent {
	answer := &ai.AssistantMessage{Model: model, StopReason: ai.StopReasonStop}
	if text := message.TextContent(); text != "" {
		answer.Content = append(answer.Content, ai.TextContent{Text: text})
	}
	for _, c := range message.ToolCalls() {
		call := ai.ToolCall{ID: c.ID, Name: c.Name}
		if err := json.Unmarshal(c.Args, &call.Arguments); err != nil || call.Arguments == nil {
			call.ArgumentsError = "expected a JSON object for " + c.Name
		}
		answer.Content = append(answer.Content, call)
		answer.StopReason = ai.StopReasonToolUse
	}
	if message.StopReason == chat.StopReasonLength {
		answer.StopReason = ai.StopReasonLength
	}
	return ai.DoneEvent{Message: answer, Reason: answer.StopReason}
}

// A recovered JSON object must not authorize execution of truncated input.
func (r *piRun) checkArguments(_ context.Context, id, name string, _ json.RawMessage) pi.ToolCallHookResult {
	for _, c := range r.response.ToolCalls() {
		if c.ID == id && c.Name == name && c.ArgsInvalid {
			return pi.ToolCallHookResult{Block: true, Reason: "Invalid JSON arguments for " + name + ". Retry with a complete JSON object."}
		}
	}
	return pi.ToolCallHookResult{}
}
