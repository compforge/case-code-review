package harness

import (
	"encoding/json"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/recording"
)

func emitExecutionEvent(sink EventSink, recorder *executionRecorder, event chat.Event, runID string) {
	if event.Type == chat.EventContextProjected {
		return
	}
	if event.Type == chat.EventContextCompacted && event.Compaction != nil {
		compaction := &recording.ContextCompaction{
			Reason: string(event.Compaction.Reason), Committed: event.Compaction.Committed,
			TokensBefore: event.Compaction.TokensBefore, TokensAfter: event.Compaction.TokensAfter,
			MessagesBefore: event.Compaction.MessagesBefore, MessagesAfter: event.Compaction.MessagesAfter,
			Summarized: event.Compaction.Summarized,
		}
		if sink != nil {
			sink.OnExecutionEvent(ExecutionEvent{Type: EventContextCompacted, Compaction: compaction})
		}
		return
	}
	if sink == nil {
		return
	}

	out := ExecutionEvent{}
	switch event.Type {
	case chat.EventModelResponse:
		out.Type = EventModelResponse
		recorded := recorder.nextModel()
		out.Alias = recorded.alias
		out.Model = recorded.model
		out.Duration = recorded.duration
		if message, ok := event.Message.(chat.Message); ok {
			out.Message = &message
			out.Usage = message.Usage
		}
	case chat.EventToolExecStart:
		out.Type = EventToolStart
		out.ToolCallID = event.ToolID
		out.Tool = event.Tool
		out.Arguments = cloneRaw(event.Args)
	case chat.EventToolExecEnd:
		out.Type = EventToolEnd
		out.ToolCallID = event.ToolID
		out.Tool = event.Tool
		out.Result = cloneRaw(event.Result)
		out.IsError = event.IsError
		recorded := recorder.call(event.ToolID)
		out.Arguments = json.RawMessage(recorded.arguments)
		out.Duration = recorded.duration
	case chat.EventError:
		out.Type = EventExecutionError
		out.Err = event.Err
	case chat.EventAgentEnd:
		out.Type = EventExecutionEnd
		if event.Summary != nil {
			out.EndReason = string(event.Summary.EndReason)
		}
	default:
		return
	}
	sink.OnExecutionEvent(out)
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), raw...)
}
