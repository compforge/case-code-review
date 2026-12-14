package llm

import (
	"context"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// observeStream forwards provider progress unchanged and observes one terminal
// outcome. sourceEnded distinguishes provider completion from caller cancellation;
// a canceled router may still report its admitted attempt's usage later.
func observeStream(ctx context.Context, source <-chan chat.StreamEvent, finish func(chat.Message, error, bool) (chat.Message, error)) <-chan chat.StreamEvent {
	output := make(chan chat.StreamEvent, 1)
	go func() {
		defer close(output)
		var partial chat.Message
		terminal := func(event chat.StreamEvent, sourceEnded bool) {
			event.Message, event.Err = finish(event.Message, event.Err, sourceEnded)
			if event.Err != nil {
				event.Type = chat.StreamEventError
			}
			select {
			case output <- event:
			case <-ctx.Done():
			}
		}
		for {
			select {
			case <-ctx.Done():
				terminal(chat.StreamEvent{Type: chat.StreamEventError, Message: partial, Err: ctx.Err()}, false)
				return
			case event, ok := <-source:
				if !ok {
					terminal(chat.StreamEvent{Type: chat.StreamEventError, Message: partial, Err: &chat.PartialStreamError{Partial: partial}}, true)
					return
				}
				if event.Message.Role != "" || len(event.Message.Content) > 0 || event.Message.Usage != nil {
					partial = event.Message
				}
				if event.Type == chat.StreamEventDone || event.Type == chat.StreamEventError {
					event.Message = partial
					if event.Type == chat.StreamEventError && event.Err == nil {
						event.Err = &chat.PartialStreamError{Partial: partial}
					}
					terminal(event, true)
					return
				}
				select {
				case output <- event:
				case <-ctx.Done():
					terminal(chat.StreamEvent{Type: chat.StreamEventError, Message: partial, Err: ctx.Err()}, false)
					return
				}
			}
		}
	}()
	return output
}
