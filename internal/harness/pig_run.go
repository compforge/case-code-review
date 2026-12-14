package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	pi "github.com/Pi-in-Go/PiG/agent"
	"github.com/Pi-in-Go/PiG/ai"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
)

// piRun binds one PiG invocation to a CCR execution. Only the typed transcript
// and its artifacts survive a run. In particular a Lane never retains closures
// over the previous hypothesis, its tools or its deadlines.
// +link=component://docs/harness.md
type piRun struct {
	*Execution
	ctx         context.Context
	timing      *executionOperations
	runID       string
	state       chat.AgentState
	materials   *msg.MaterialSet
	summary     chat.RunSummary
	executor    *chat.ModelExecutor
	specs       []chat.ToolSpec
	call        chat.Execution
	response    chat.Message
	pending     string
	background  chan compactResult
	compactions int
	events      sync.Mutex
}

func (e *Execution) runPi(ctx context.Context, timing *executionOperations, runID string, state chat.AgentState, prompts []chat.AgentMessage) chat.Event {
	r := &piRun{Execution: e, timing: timing, runID: runID, state: state, materials: msg.NewMaterialSet(state.Artifacts)}
	r.summary = chat.RunSummary{
		TurnCount:        state.Progress.CompletedTurns,
		ToolCalls:        state.Progress.ToolCalls,
		ToolErrors:       state.Progress.ToolErrors,
		LengthRecoveries: state.Progress.LengthRecoveries,
	}
	r.executor = e.newModelExecutor(timing, func(ev chat.Event) {
		e.observeModelRequest(ev)
		r.emit(ev)
	})
	var tools []pi.AgentTool
	for _, t := range e.tools {
		tools = append(tools, piTool{Tool: t, run: r})
	}
	var inputs []pi.AgentMessage
	if len(prompts) > 0 {
		inputs = []pi.AgentMessage{{Custom: map[string]any{"role": "reviewInput", "messages": prompts}}}
	}
	stop := chat.EndReasonStop
	var err error
	if r.summary.TurnCount >= e.spec.MaxTurns {
		stop = chat.EndReasonMaxTurns
	} else {
		config := pi.AgentLoopConfig{
			Model:          &ai.Model{ID: e.spec.Model, Capabilities: ai.ModelCapabilities{ContextWindow: e.spec.ContextWindow}},
			MaxTurns:       e.spec.MaxTurns - r.summary.TurnCount,
			ToolExecution:  pi.ToolModeSequential,
			PrepareRequest: r.prepare,
			FinishTurn:     r.finishTurn,
		}
		// The host owns the provider-specific history (including opaque reasoning
		// signatures). PiG owns turn scheduling, argument validation and tool calls.
		runCtx, cancel := context.WithCancel(ctx)
		r.ctx = runCtx
		_, err = pi.RunAgentLoop(runCtx, inputs, pi.AgentContext{Tools: tools}, config, r.onPiEvent, r.stream)
		cancel()
		if r.background != nil {
			<-r.background
		}
		switch {
		case ctx.Err() != nil:
			stop, err = chat.EndReasonAborted, ctx.Err()
		case errors.Is(err, pi.ErrMaxTurnsReached):
			stop, err = chat.EndReasonMaxTurns, nil
		case err != nil:
			stop = chat.EndReasonError
		case r.response.StopReason == chat.StopReasonLength:
			stop = chat.EndReasonLength
		}
	}
	if err != nil {
		if r.call.TurnIndex > r.summary.TurnCount {
			r.emit(chat.Event{Type: chat.EventTurnEnd, TurnIndex: r.call.TurnIndex, Err: err})
		}
		r.emit(chat.Event{Type: chat.EventError, Err: err})
	}
	r.state.Artifacts = r.materials.ListArtifacts()
	r.summary.EndReason = stop
	r.state.Progress = chat.RunProgress{
		EndReason:        stop,
		CompletedTurns:   r.summary.TurnCount,
		ToolCalls:        r.summary.ToolCalls,
		ToolErrors:       r.summary.ToolErrors,
		LengthRecoveries: r.summary.LengthRecoveries,
	}
	end := chat.Event{Type: chat.EventAgentEnd, State: &r.state, Summary: &r.summary, Timestamp: time.Now()}
	r.emit(end)
	e.summary = &r.summary
	e.runErr = err
	return end
}

// All recording and callbacks are serialized, including concurrent summary
// requests. Recording errors remain advisory and cannot abort a review.
func (r *piRun) emit(ev chat.Event) {
	r.events.Lock()
	defer r.events.Unlock()
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	if r.localRun != nil && r.recordingErr == nil {
		r.recordingError(r.localRun.Record(recordableEvent(ev)))
	}
	r.timing.observe(ev)
	if ev.Type == chat.EventAgentEnd || (ev.Type == chat.EventError && errors.Is(ev.Err, errExplorationExpired)) {
		return
	}
	emitExecutionEvent(r.spec.Events, r.recorder, ev, r.runID)
	if ev.Type == chat.EventToolExecEnd && ev.Tool != tool.TaskDone.Name() {
		r.recorder.finishTool(ev.ToolID)
	}
}

func (r *piRun) commit(messages ...chat.AgentMessage) {
	if len(messages) == 0 {
		return
	}
	r.state.Messages = append(r.state.Messages, messages...)
	r.materials.Observe(messages)
	for _, m := range messages {
		r.emit(chat.Event{Type: chat.EventMessageEnd, Message: m})
	}
}

func (r *piRun) prepare(ctx context.Context, req pi.PrepareRequestContext) (*pi.AgentRequestUpdate, error) {
	turn := r.summary.TurnCount + 1
	r.call = chat.Execution{Kind: chat.ExecutionKindModel, ID: fmt.Sprintf("model-%d", turn), TurnIndex: turn, Attempt: 1}

	if r.pending != "" {
		r.commit(chat.UserMsg(r.pending))
		r.pending = ""
	}
	extra, err := r.beforeTurn(ctx, chat.BeforeTurnContext{TurnIndex: turn, Context: chat.AgentContext{Messages: r.state.Messages}})
	if err != nil {
		return nil, err
	}
	r.commit(extra...)
	// Keep PiG's tool declarations across turns. FinishTurn already committed
	// the raw replies, and StreamFn projects those through CCR's input budget.
	var declarations []pi.AgentMessage
	for _, message := range req.Context.Messages {
		if message.System != nil {
			declarations = append(declarations, message)
		}
	}
	req.Context.Messages = declarations
	return &pi.AgentRequestUpdate{Context: &req.Context}, nil
}

func (r *piRun) stream(ctx context.Context, _ *ai.Model, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	// The executable loadout is fixed for this Run. Take declarations from PiG
	// so that the router and compactor see the same schemas PiG validates.
	if r.specs == nil {
		for _, schema := range ai.GetCurrentTools(transcript.Messages()) {
			r.specs = append(r.specs, chat.ToolSpec{Name: schema.Name, Description: schema.Description, Parameters: schema.Parameters})
		}
	}
	result, err := r.request(ctx)
	if err != nil {
		return nil, err
	}
	r.response = result.Message
	r.state.TotalUsage.Add(r.response.Usage)
	switch r.response.StopReason {
	case chat.StopReasonError, chat.StopReasonAborted, chat.StopReasonSafety:
		return nil, fmt.Errorf("model stopped without completing the turn: %s", r.response.StopReason)
	}
	answer := &ai.AssistantMessage{Model: r.spec.Model, StopReason: ai.StopReasonStop}
	if text := r.response.TextContent(); text != "" {
		answer.Content = append(answer.Content, ai.TextContent{Text: text})
	}
	for _, c := range r.response.ToolCalls() {
		call := ai.ToolCall{ID: c.ID, Name: c.Name}
		if err := json.Unmarshal(c.Args, &call.Arguments); err != nil || call.Arguments == nil {
			call.ArgumentsError = "expected a JSON object for " + c.Name
		}
		answer.Content = append(answer.Content, call)
		answer.StopReason = ai.StopReasonToolUse
	}
	if r.response.StopReason == chat.StopReasonLength {
		answer.StopReason = ai.StopReasonLength
	}
	stream := ai.NewAssistantMessageEventStream()
	if err := stream.Push(ai.DoneEvent{Message: answer, Reason: answer.StopReason}); err != nil {
		return nil, err
	}
	return stream, nil
}

// +spec=`A successful terminal submission anywhere in a tool batch ends the turn. Rejected submissions and premature text receive the domain reminder.`
func (r *piRun) finishTurn(ctx context.Context, turn pi.AgentTurnContext) (*pi.AgentTurnDecision, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	calls := r.response.ToolCalls()
	if len(calls) != len(turn.ToolResults) {
		return nil, fmt.Errorf("PiG returned %d results for %d calls", len(turn.ToolResults), len(calls))
	}
	for i, reply := range turn.ToolResults {
		if calls[i].ID != reply.ToolCallID || calls[i].Name != reply.ToolName {
			return nil, fmt.Errorf("PiG result %q does not match tool call %q", reply.ToolCallID, calls[i].ID)
		}
	}
	r.summary.TurnCount++
	r.commit(r.response)
	trigger := chat.StopTriggerEndTurn

	for i, reply := range turn.ToolResults {
		result := toolResult(reply.ToolCallID, reply.ToolName, reply.Text(), reply.IsError)

		if !reply.IsError && r.shouldStopAfterTool(reply.ToolName) {
			trigger = chat.StopTriggerAfterTool
		}
		r.summary.ToolCalls++
		if reply.IsError {
			r.summary.ToolErrors++
		}
		r.commit(decodeToolMessage(calls[i], result))
	}
	ev := chat.Event{Type: chat.EventModelResponse, Execution: &r.call, Message: r.response}
	action := pi.AgentTurnEnd
	switch {
	case r.response.StopReason == chat.StopReasonLength:
		limit := 3
		if n := r.spec.MaxLengthRecoveries; n != nil {
			limit = max(0, *n)
		}
		willRecover := r.summary.LengthRecoveries < limit && r.summary.TurnCount < r.spec.MaxTurns
		ev.LengthRecovery = &chat.LengthRecoveryInfo{Count: r.summary.LengthRecoveries, Limit: limit, WillRecover: willRecover}
		if willRecover {
			r.summary.LengthRecoveries++
			r.pending = "The previous response was cut off. Continue from where you stopped."
			action = pi.AgentTurnContinue
		}
	case len(turn.ToolResults) > 0 && trigger != chat.StopTriggerAfterTool:
		action = pi.AgentTurnContinue
	default:
		decision := r.stopGuard(ctx, chat.StopInfo{Trigger: trigger})
		if !decision.Allow {
			r.pending = decision.InjectMessage
			action = pi.AgentTurnContinue
		}
	}
	r.emit(ev)
	r.emit(chat.Event{Type: chat.EventTurnEnd, TurnIndex: r.call.TurnIndex, Message: r.response})
	return &pi.AgentTurnDecision{Action: action}, nil
}
