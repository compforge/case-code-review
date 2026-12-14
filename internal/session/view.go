package session

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/compforge/agent-ledger/go/common"
	view "github.com/compforge/agent-ledger/go/observation"
	pig "github.com/compforge/agent-ledger/go/pig/observation"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
	"github.com/qiankunli/case-code-review/internal/transcript/codec"
)

// ReadSessionView maps CCR's recorded PiG callbacks to a single session. The
// caller joins execution coordinates to Jobs without projecting other Lanes.
func ReadSessionView(reader io.Reader, c codec.Codec) (view.SessionView, error) {
	var runtime *pig.Runtime
	models := map[string]*view.ModelCall{}
	prefix, err := Read(reader, func(rec Record) error {
		if runtime == nil {
			runtime = pig.NewRuntime(rec.SessionID)
		}
		if rec.Type == Checkpoint {
			return nil
		}
		var d EventData
		if len(rec.Data) > 0 {
			if err := json.Unmarshal(rec.Data, &d); err != nil {
				return err
			}
		}
		timeAt := rec.Timestamp.Format(time.RFC3339Nano)
		ref := view.SourceRef{Source: "pig", ID: fmt.Sprint(rec.Seq)}
		n := view.Node{ID: "record:" + ref.ID, RunID: rec.RunID, StartedAt: timeAt, Evidence: []view.SourceRef{ref}, Attributes: map[string]any{"record_type": rec.Type}}
		var id string
		if e := rec.Execution; e != nil {
			n.Attributes["execution"] = *e
			key, _ := json.Marshal([]any{rec.RunID, string(e.Kind) + "_call", e.ID, e.Attempt})
			id = "call:" + string(key)
		}
		switch chat.EventType(rec.Type) {
		case chat.EventModelExecStart:
			n.ID = id
			model := &view.ModelCall{Node: n}
			models[id] = model
			return runtime.Add(view.Nodes{model})
		case chat.EventModelRequest:
			model := models[id]
			if model == nil || d.ModelRequest == nil {
				return fmt.Errorf("model request without start or input %s", id)
			}
			raw, err := json.Marshal(d.ModelRequest)
			if err != nil {
				return err
			}
			model.Request = &common.CallRequest{Input: raw}
			model.Evidence = append(model.Evidence, ref)
			return nil
		case chat.EventModelExecEnd:
			out := &common.CallResponse{Output: d.Message}
			status := "completed"
			if d.Error != "" {
				status = "failed"
				out.Error = &common.CallError{Type: "model", Message: d.Error}
				out.Output = d.PartialMessage
			}
			if len(out.Output) > 0 {
				var m chat.Message
				if err := c.Unmarshal(out.Output, &m); err != nil {
					return err
				}
				out.FinishReason = string(m.StopReason)
				switch m.StopReason {
				case chat.StopReasonAborted:
					status = "cancelled"
				case chat.StopReasonSafety, chat.StopReasonError:
					status = "failed"
				}
				if u := m.Usage; u != nil {
					out.Usage = &common.Usage{InputTokens: new(int64(u.Input)), OutputTokens: new(int64(u.Output)), CacheReadInputTokens: new(int64(u.CacheRead)), CacheWriteInputTokens: new(int64(u.CacheWrite)), TotalTokens: new(int64(u.TotalTokens))}
					if u.Model != "" {
						out.Model = &common.Model{ID: u.Model, Provider: u.Provider}
					}
				}
			}
			delete(models, id)
			return runtime.Complete(id, timeAt, status, out, ref)
		case chat.EventToolExecStart, chat.EventToolExecEnd:
			n.ID = id
			ev := pig.ToolEvent{Type: "tool_execution_start", ToolCallID: d.ToolID, ToolName: d.Tool, Args: d.Args}
			if rec.Type == string(chat.EventToolExecEnd) {
				ev.Type = "tool_execution_end"
				ev.IsError = d.IsError
				n.FinishedAt = timeAt
				if d.ToolResult != nil {
					raw, err := json.Marshal(d.ToolResult)
					if err != nil {
						return err
					}
					ev.Result = raw
				}
			}
			return runtime.ObserveTool(n, ev)
		case chat.EventMessageEnd:
			var m chat.AgentMessage
			if len(d.Message) == 0 {
				return nil
			}
			if err := c.Unmarshal(d.Message, &m); err != nil {
				return err
			}
			if m.GetRole() == chat.RoleUser {
				return runtime.Add(view.Nodes{&view.Input{Node: n, Content: d.Message}})
			}
			return nil
		}
		return runtime.Add(view.Nodes{&view.Operation{Node: n, Operation: "pig." + rec.Type, Data: rec.Data}})
	})
	if runtime == nil {
		return view.SessionView{}, err
	}
	result, check := runtime.Finish()
	if prefix.TruncatedTail {
		result.Issues = append(result.Issues, "incomplete trailing session record")
	}
	if err != nil {
		return result, err
	}
	return result, check
}
