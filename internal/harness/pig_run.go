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
	timing      *executionOperations
	runID       string
	usage       chat.Usage
	accepted    map[*pi.AssistantMessage][]chat.AgentMessage
	materials   *msg.MaterialSet
	summary     chat.RunSummary
	executor    *chat.ModelExecutor
	specs       []chat.ToolSpec
	call        chat.Execution
	response    chat.Message
	agent       *pi.Agent
	streamErr   error
	compactions int
	events      sync.Mutex
}

func (e *Execution) runPi(ctx context.Context, timing *executionOperations, runID string, state chat.AgentState, prompts []chat.AgentMessage) chat.Event {
	r := &piRun{
		Execution: e, timing: timing, runID: runID, usage: state.TotalUsage,
		accepted:  make(map[*pi.AssistantMessage][]chat.AgentMessage),
		materials: msg.NewMaterialSet(state.Artifacts),
	}
	r.summary = chat.RunSummary{
		TurnCount:        state.Progress.CompletedTurns,
		ToolCalls:        state.Progress.ToolCalls,
		ToolErrors:       state.Progress.ToolErrors,
		LengthRecoveries: state.Progress.LengthRecoveries,
	}
	r.executor = e.newModelExecutor(timing, func(ev chat.Event) {
		// Projections used for admission may be superseded by compaction.
		// Only publish the view associated with this conversation attempt.
		if ev.Type == chat.EventModelRequest && ev.Execution.ParentID == "" {
			items := e.contextManager.observeRequest(*ev.Execution)
			r.emit(chat.Event{Type: chat.EventContextProjected, Execution: ev.Execution, ContextItems: items})
		}
		r.emit(ev)
	})
	var tools []pi.AgentTool
	for _, t := range e.tools {
		tools = append(tools, piTool{Tool: t, run: r})
	}
	stop := chat.EndReasonStop
	var err error
	if r.summary.TurnCount >= e.spec.MaxTurns {
		stop = chat.EndReasonMaxTurns
	} else {
		r.agent, err = pi.NewAgent(pi.AgentOptions{
			InitialState:     &pi.AgentInitialState{Messages: reviewInputs(state.Messages)},
			Model:            &ai.Model{ID: e.spec.Model, Capabilities: ai.ModelCapabilities{ContextWindow: e.spec.ContextWindow}},
			Tools:            tools,
			MaxTurns:         e.spec.MaxTurns - r.summary.TurnCount,
			ToolExecution:    pi.ToolModeSequential,
			PrepareRequest:   r.prepare,
			FinishTurn:       r.finishTurn,
			StreamFn:         r.stream,
			AfterEvent:       r.onPiEvent,
			OnMessagePersist: r.persist,
		})
		if err == nil {
			// An empty prompt still starts the wrap-up run. The retained Lane
			// history is already committed and must not emit input events again.
			err = r.agent.PromptMessages(ctx, reviewInputs(prompts))
			state.Messages = r.history()
			if r.streamErr != nil {
				err = r.streamErr
			} else if err == nil && r.agent.ErrorMessage() != "" {
				err = errors.New(r.agent.ErrorMessage())
			}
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
	state.Artifacts = r.materials.ListArtifacts()
	state.TotalUsage = r.usage
	r.summary.EndReason = stop
	state.Progress = chat.RunProgress{
		EndReason:        stop,
		CompletedTurns:   r.summary.TurnCount,
		ToolCalls:        r.summary.ToolCalls,
		ToolErrors:       r.summary.ToolErrors,
		LengthRecoveries: r.summary.LengthRecoveries,
	}
	end := chat.Event{Type: chat.EventAgentEnd, State: &state, Summary: &r.summary, Timestamp: time.Now()}
	r.emit(end)
	e.summary = &r.summary
	e.runErr = err
	return end
}

// Serialize recording and callbacks from model streams and tool execution.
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

func (r *piRun) observeMessages(messages ...chat.AgentMessage) {
	if len(messages) == 0 {
		return
	}
	r.materials.Observe(messages)
	for _, m := range messages {
		r.emit(chat.Event{Type: chat.EventMessageEnd, Message: m})
	}
}

// PiG owns the ordered conversation. A completed assistant message identifies
// its typed response and receipts, including signatures PiG cannot represent.
// Failed synthetic assistant messages have no accepted batch.
func (r *piRun) history() []chat.AgentMessage {
	messages := r.agent.Messages()
	history := make([]chat.AgentMessage, 0, len(messages))
	for _, m := range messages {
		if m.Assistant != nil {
			history = append(history, r.accepted[m.Assistant]...)
		} else if input, ok := m.Custom["messages"].([]chat.AgentMessage); ok {
			history = append(history, input...)
		}
	}
	return history
}

func reviewInputs(messages []chat.AgentMessage) []pi.AgentMessage {
	if len(messages) == 0 {
		return nil
	}
	return []pi.AgentMessage{reviewInput(messages...)}
}

// PiG admits prompts and steering through the same message_end lifecycle.
// Custom inputs retain CCR's typed diff and file material until projection.
func reviewInput(messages ...chat.AgentMessage) pi.AgentMessage {
	return pi.AgentMessage{Custom: map[string]any{"role": "reviewInput", "messages": messages}}
}

func (r *piRun) persist(message pi.AgentMessage) error {
	if messages, ok := message.Custom["messages"].([]chat.AgentMessage); ok {
		r.observeMessages(messages...)
	}
	return nil
}

func (r *piRun) steer(text string) {
	if text != "" {
		r.agent.Steer(reviewInput(chat.UserMsg(text)))
	}
}

func (r *piRun) prepare(ctx context.Context, req pi.PrepareRequestContext) (*pi.AgentRequestUpdate, error) {
	turn := r.summary.TurnCount + 1
	r.call = chat.Execution{Kind: chat.ExecutionKindModel, ID: fmt.Sprintf("model-%d", turn), TurnIndex: turn, Attempt: 1}

	extra, err := r.beforeTurn(ctx, chat.BeforeTurnContext{TurnIndex: turn, Context: chat.AgentContext{Messages: r.history()}})
	if err != nil {
		return nil, err
	}
	if len(extra) > 0 {
		r.agent.SetMessages(append(r.agent.Messages(), reviewInput(extra...)))
		r.observeMessages(extra...)
	}
	// Keep PiG's tool declarations across turns. FinishTurn already committed
	// the raw replies, and StreamFn projects those through CCR's input budget.
	req.Context.Messages = toolDeclarations(req.Context.Messages)
	return &pi.AgentRequestUpdate{Context: &req.Context}, nil
}

func toolDeclarations(messages []pi.AgentMessage) []pi.AgentMessage {
	var declarations []pi.AgentMessage
	for _, m := range messages {
		if m.System != nil {
			declarations = append(declarations, m)
		}
	}
	return declarations
}

func (r *piRun) stream(ctx context.Context, _ *ai.Model, transcript ai.TranscriptContext, _ ai.StreamOptions) (_ *ai.AssistantMessageEventStream, err error) {
	// Agent turns a failed stream setup into a synthetic assistant response.
	// Preserve Go error identity for budget, cancellation and wrap-up decisions.
	defer func() { r.streamErr = err }()
	// The executable loadout is fixed for this Run. Take declarations from PiG
	// so that the router and compactor see the same schemas PiG validates.
	if r.specs == nil {
		for _, schema := range ai.GetCurrentTools(transcript.Messages()) {
			r.specs = append(r.specs, chat.ToolSpec{Name: schema.Name, Description: schema.Description, Parameters: schema.Parameters})
		}
	}
	// The agent and PiG provider share a continuation queue. Yield the
	// agent turn while CCR waits for the provider to publish its events.
	var result chat.ModelResult
	if turn := ai.StreamObservationFromContext(ctx); turn != nil {
		err = turn.Await(func() error {
			var callErr error
			result, callErr = r.request(ctx)
			return callErr
		})
	} else {
		result, err = r.request(ctx)
	}
	if err != nil {
		return nil, err
	}
	r.response = result.Message
	r.usage.Add(r.response.Usage)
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
	if r.streamErr != nil || turn.Message.StopReason == ai.StopReasonError || turn.Message.StopReason == ai.StopReasonAborted {
		return nil, nil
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
	batch := []chat.AgentMessage{r.response}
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
		batch = append(batch, decodeToolMessage(calls[i], result))
	}
	r.accepted[turn.Message] = batch
	r.observeMessages(batch...)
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
			r.steer("The previous response was cut off. Continue from where you stopped.")
			action = pi.AgentTurnContinue
		}
	case len(turn.ToolResults) > 0 && trigger != chat.StopTriggerAfterTool:
		action = pi.AgentTurnContinue
	default:
		decision := r.stopGuard(ctx, chat.StopInfo{Trigger: trigger})
		if !decision.Allow {
			r.steer(decision.InjectMessage)
			action = pi.AgentTurnContinue
		}
	}
	r.emit(ev)
	r.emit(chat.Event{Type: chat.EventTurnEnd, TurnIndex: r.call.TurnIndex, Message: r.response})
	return &pi.AgentTurnDecision{Action: action}, nil
}
