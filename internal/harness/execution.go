package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/compforge/agentgo"
	"github.com/compforge/agentgo/codec"
	agentsession "github.com/compforge/agentgo/session"
	"github.com/compforge/go-stdx/uuid"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/telemetry"
)

var errExplorationExpired = errors.New("exploration request deadline reached")

const defaultCompletionPrompt = "The review is not complete until you call task_done. Finish any required result tool calls, then call task_done."

const (
	OutcomeCompleted = "completed"
	OutcomeTruncated = "truncated"
	OutcomeTimeout   = "timeout"
	OutcomeAborted   = "aborted"
	OutcomeLLMError  = "llm_error"
)

// ExecutionSpec is the immutable input for one Harness execution.
//
// +spec=`Messages contains full AgentMessages; Harness must not pre-project them before AgentGo ContextManager requests compaction`
// +case:id=full_messages_enter_harness,desc=`execution starts with compactable domain messages`,expect=`first unconstrained model request sees full content and Raw remains full after later compaction`
type ExecutionSpec struct {
	// SessionCodecOptions register caller-owned message representations. The Session protocol remains AgentGo-owned.
	SessionCodecOptions []codec.Option
	ChatModel           agentgo.ChatModel
	Model               string
	Messages            []agentgo.AgentMessage
	ToolDefs            []llm.ToolDef
	// ToolGroup binds a caller-owned group to this execution and its middleware.
	ToolGroup           agentgo.ToolGroup
	Tools               *tool.Registry
	ToolHandler         ToolHandler
	Session             *recording.Review
	Scope               recording.Scope
	TaskType            recording.TaskType
	Events              EventSink
	TurnContext         TurnContextProvider
	MaxTurns            int
	MaxTokens           int // output limit for one completion
	ReasoningEffort     string
	MaxLengthRecoveries *int // nil retains AgentGo default; zero disables continuations
	ContextWindow       int  // input limit after reserving output capacity
	FileDedupEnabled    bool
	FileEvictEnabled    bool
	WrapUpPrompt        string
	// WrapUpAfterTurns ends open-ended investigation after this many complete
	// turns. Zero disables this investigation limit; turn, deadline, and token
	// reserves still apply when WrapUpPrompt is set.
	WrapUpAfterTurns int
	// WrapUpAt closes investigation at this instant without canceling Run's
	// context. Zero disables this boundary; callers retain cancellation ownership.
	WrapUpAt time.Time
	// WrapUpDeadline supplies an adjustable exploration boundary, evaluated at
	// turn, model-call and tool boundaries. It must be safe for concurrent calls.
	WrapUpDeadline func() time.Time
	// WrapUpAllowedTools are the result tools permitted during the first
	// wrap-up request. Tool schemas stay stable; middleware enforces this policy.
	// The final corrective request permits only the completion tool, if present.
	// Nil leaves tool execution unchanged for text-only reminders.
	WrapUpAllowedTools []string
	// CompletionTool is the domain-selected terminal tool. Empty defaults to
	// task_done unless NaturalCompletion is enabled. A non-default tool completes
	// only when its ToolHandler returns a completed checkpoint, so invalid
	// submissions remain recoverable.
	CompletionTool   string
	CompletionPrompt string
	// NaturalCompletion lets a final assistant turn complete the execution
	// without a terminal tool. Result tools remain non-terminal during normal
	// work; once wrap-up closes investigation, a successfully accepted allowed
	// result also ends the run without spending another model turn.
	NaturalCompletion bool
	// LoopSession retains conversation state across sequential executions.
	// Nil creates a session scoped to this execution.
	LoopSession *LoopSession
	// CompletionCheck lets a domain reject its completion tool until required
	// outputs exist. Harness owns the stop mechanics but does not interpret
	// what "complete" means for the caller's execution.
	CompletionCheck         func(context.Context) (complete bool, guidance string)
	CompressionSystemPrompt string
	CompressionPrompt       string

	CompressionPrefixPrompt string
}

// ExecutionResult contains runtime facts only. Unit coverage and Finding
// judgment remain Runner responsibilities.
type ExecutionResult struct {
	ID         string
	Duration   time.Duration
	State      string
	Reason     string
	Usage      agentgo.Usage
	Turns      int
	ToolCalls  int
	ToolErrors int
}

// Execution owns one Harness run from immutable input through terminal result.
// Each execution binds fresh tools, context projection and completion state.
// A caller-owned LoopSession retains conversation state between executions.
type Execution struct {
	id           string
	spec         ExecutionSpec
	localSession *agentsession.Session
	localRun     *agentsession.Run
	sessionPath  string
	recordingErr error

	recorder             *executionRecorder
	contextManager       *contextManager
	model                agentgo.ChatModel
	tools                []agentgo.Tool
	turns                *turnController
	completionTool       string
	completionPrompt     string
	naturalCompletion    bool
	wrapUpAllowed        map[string]bool
	wrapUpResultAccepted atomic.Bool
	// wrapUpRequestCount advances once per logical model call after wrap-up.
	// AgentGo retries retain the attempt coordinate, so retries do not consume the
	// single corrective request.
	wrapUpRequestCount atomic.Int32
	// wrapUpFinalTurnGranted bounds a model that ignores the hard close: after
	// one corrective completion turn, another non-terminal response stops as
	// truncated instead of spending the remaining provider turn budget.
	wrapUpFinalTurnGranted atomic.Bool
	wrapUpForcedStop       atomic.Bool

	started   atomic.Bool
	completed atomic.Bool
	summary   *agentgo.RunSummary
	runErr    error

	contextMu       sync.Mutex
	contextMessages []agentgo.AgentMessage
}

// NewExecution validates and assembles one isolated Harness execution.
func NewExecution(spec ExecutionSpec) (*Execution, error) {
	if spec.ChatModel == nil {
		return nil, fmt.Errorf("harness: chat model is required")
	}
	if len(spec.Messages) == 0 {
		return nil, fmt.Errorf("harness: at least one message is required")
	}

	// The execution owns its input snapshot; later caller mutations cannot
	// change a run that has already been assembled.
	spec.Messages = rawMessages(spec.Messages)
	e := &Execution{
		id:                uuid.V4(),
		spec:              spec,
		completionTool:    spec.CompletionTool,
		completionPrompt:  spec.CompletionPrompt,
		naturalCompletion: spec.NaturalCompletion,
	}
	if e.completionTool == "" && !e.naturalCompletion {
		e.completionTool = tool.TaskDone.Name()
	}
	if e.completionPrompt == "" && !e.naturalCompletion {
		if e.completionTool == tool.TaskDone.Name() {
			e.completionPrompt = defaultCompletionPrompt
		} else {
			e.completionPrompt = fmt.Sprintf(
				"The task is not complete until you successfully call %s.", e.completionTool,
			)
		}
	}
	if e.completionTool != "" && e.completionTool != tool.TaskDone.Name() && !hasToolDef(spec.ToolDefs, e.completionTool) {
		return nil, fmt.Errorf("harness: completion tool %q is not defined", e.completionTool)
	}
	e.recorder = newExecutionRecorder(spec, e.id)
	e.model = spec.ChatModel
	e.contextManager = newContextManager(spec, spec.ChatModel)
	e.turns = newTurnController(spec)
	e.tools = adaptTools(spec.ToolDefs, spec.Tools, &e.completed, e.completionTool)
	if spec.ToolGroup != nil {
		e.tools = append(e.tools, spec.ToolGroup)
	}
	if len(spec.WrapUpAllowedTools) > 0 {
		e.wrapUpAllowed = make(map[string]bool, len(spec.WrapUpAllowedTools))
		for _, name := range spec.WrapUpAllowedTools {
			e.wrapUpAllowed[name] = true
		}
		if e.completionTool != "" {
			e.wrapUpAllowed[e.completionTool] = true
		}
	}
	return e, nil
}

func rawMessages(messages []agentgo.AgentMessage) []agentgo.AgentMessage {
	out := make([]agentgo.AgentMessage, len(messages))
	for i, message := range messages {
		out[i] = message.Raw()
	}
	return out
}

// Run drives the Execution to one terminal result. An Execution is single-use:
// reusing it would mix recorder, context, and completion state across loops.
// +spec=`Only an expired exploration child request may resume once for wrap-up; caller cancellation, hard deadlines and provider errors remain terminal`
// +why=`The committed AgentGo state preserves accepted results and spent turns while a fresh run namespace keeps failed and recovery requests distinct`
func (e *Execution) Run(ctx context.Context) (ExecutionResult, error) {
	if !e.started.CompareAndSwap(false, true) {
		return ExecutionResult{}, fmt.Errorf("harness: execution has already run")
	}

	session := e.spec.LoopSession
	if session == nil {
		session = &LoopSession{}
		defer func() { e.recordingError(session.Close()) }()
	}
	if err := session.acquire(); err != nil {
		return ExecutionResult{}, err
	}
	defer session.release()
	e.openSession(session)
	e.beginRun()
	defer e.closeRun()
	startedAt := time.Now()
	ctx, timing := e.beginOperations(ctx, startedAt)
	e.bindRun(timing)
	config := agentgo.LoopConfig{
		Model:                    e.model,
		MaxTurns:                 e.spec.MaxTurns,
		ThinkingLevel:            agentgo.ThinkingLevel(e.spec.ReasoningEffort),
		MaxLengthRecoveries:      e.spec.MaxLengthRecoveries,
		ContextManager:           e.contextManager,
		Project:                  e.contextManager.Project,
		CompactAt:                e.contextManager.compactAt,
		MaxInputTokens:           e.contextManager.window,
		ToolResultMessageFactory: e.toolResultMessage,
		CommitContext:            e.replaceContext,
		CommitMessage:            e.appendContext,
		BeforeTurn:               e.beforeTurn,
		StopAfterTool:            e.shouldStopAfterTool,
		StopGuard:                e.stopGuard,
		ModelExecutor:            e.newModelExecutor(timing, e.observeModelRequest),
		ToolMiddlewares:          []agentgo.ToolMiddleware{timing.tool, e.artifactMiddleware(), e.toolMiddleware()},
	}

	config.InitialState = session.state
	history := session.state.Messages
	initial, _ := normalizeContextMessages(append(append([]agentgo.AgentMessage(nil), history...), e.spec.Messages...))
	config.InitialState.Artifacts = mergeArtifacts(session.state.Artifacts, msg.Artifacts(initial))
	e.replaceContext(agentgo.ContextCommitResult{Messages: history})
	e.contextManager.Sync(history)
	end := e.consumeRun(ctx, timing, e.runID(), config, func(config agentgo.LoopConfig) <-chan agentgo.Event {
		return agentgo.AgentLoop(ctx, e.spec.Messages, agentgo.AgentContext{Messages: history, Tools: e.tools}, config)
	})
	if errors.Is(e.runErr, errExplorationExpired) && ctx.Err() == nil && end.State != nil {
		e.closeRun()
		e.turns.finishExploration(ctx)
		if e.spec.Session != nil {
			e.spec.Session.WriteArtifactContext(ctx, "execution_wrap_up_resumed", map[string]any{
				"execution_id": e.id, "scope_id": e.spec.Scope.ID,
				"completed_turns": end.State.Progress.CompletedTurns, "reason": e.runErr.Error(),
			})
		}
		state := *end.State
		state.Progress.NextTurn = true
		config.InitialState = state
		e.runErr = nil
		e.beginRun()
		runID := e.runID()
		if e.localRun == nil {
			runID = e.id + "/wrap-up"
		}
		e.bindRun(timing)
		if timing != nil {
			timing.runID = runID
		}
		end = e.consumeRun(ctx, timing, runID, config, func(config agentgo.LoopConfig) <-chan agentgo.Event {
			return agentgo.AgentLoopContinue(ctx, agentgo.AgentContext{Messages: state.Messages, Tools: e.tools}, config)
		})
	}
	if end.State != nil {
		session.retain(*end.State)
		if e.localRun != nil && e.recordingErr == nil {
			e.recordingError(e.localRun.SaveCheckpoint(agentgo.AgentSnapshot{State: session.state}))
		}
	}
	e.closeRun()
	if errors.Is(e.runErr, errExplorationExpired) {
		emitExecutionEvent(e.spec.Events, e.recorder, agentgo.Event{Type: agentgo.EventError, Err: e.runErr}, e.id)
	}
	emitExecutionEvent(e.spec.Events, e.recorder, end, e.id)
	result, err := e.finish(ctx)
	result.ID = e.id
	result.Duration = time.Since(startedAt)
	timing.finish(result, err)
	return result, err
}

// consumeLoop keeps the Harness lifecycle open across the optional wrap-up
// continuation. Failed physical calls remain in the Session and operation.
func (e *Execution) consumeLoop(events <-chan agentgo.Event, timing *executionOperations, runID string) agentgo.Event {
	var end agentgo.Event
	for event := range events {
		if e.localRun != nil && e.recordingErr == nil {
			e.recordingError(e.localRun.Record(recordableEvent(event)))
		}
		timing.observe(event)
		switch event.Type {
		case agentgo.EventError:
			if event.Err != nil {
				e.runErr = event.Err
			}
			if errors.Is(event.Err, errExplorationExpired) {
				continue
			}
		case agentgo.EventToolExecEnd:
			emitExecutionEvent(e.spec.Events, e.recorder, event, runID)
			if event.Tool != tool.TaskDone.Name() {
				e.recorder.finishTool(event.ToolID)
			}
			continue
		case agentgo.EventAgentEnd:
			e.summary = event.Summary
			end = event
			continue
		}
		emitExecutionEvent(e.spec.Events, e.recorder, event, runID)
	}
	return end
}

func (e *Execution) modelMiddleware() agentgo.ModelMiddleware {
	return func(
		ctx context.Context,
		execution agentgo.ModelExecution,
		next agentgo.ModelExecuteFunc,
	) (agentgo.ModelResult, error) {
		callCtx := ctx
		if deadline := e.turns.modelDeadline(); !deadline.IsZero() {
			// Equal deadlines belong to the caller; separate timers can fire
			// in either order and must not admit a wrap-up after its hard limit.
			if hard, ok := ctx.Deadline(); !ok || deadline.Before(hard) {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithDeadlineCause(ctx, deadline, errExplorationExpired)
				defer cancel()
			}
		}
		if execution.Kind == agentgo.ExecutionKindModel && execution.ParentID == "" {
			e.prepareWrapUpRequest(execution)
		}
		result, err := next(callCtx, execution)
		if errors.Is(err, context.DeadlineExceeded) && context.Cause(callCtx) == errExplorationExpired && ctx.Err() == nil {
			return result, fmt.Errorf("%w: %w", errExplorationExpired, err)
		}
		return result, err
	}
}

// beforeTurn commits mode reminders through the native hook, preserving the
// static system/tool prefix and keeping the actual instruction in the transcript.
func (e *Execution) beforeTurn(ctx context.Context, turn agentgo.BeforeTurnContext) ([]agentgo.AgentMessage, error) {
	messages, err := e.turns.BeforeTurn(ctx, turn)
	if err != nil {
		return nil, err
	}
	if len(e.wrapUpAllowed) > 0 && e.wrapUpRequestCount.Load() > 0 && !e.wrapUpFinalTurnGranted.Load() {
		messages = append(messages, msg.FixedText("user", e.finalWrapUpPrompt()))
	}
	if err := msg.RegisterArtifacts(turn.Artifacts, messages); err != nil {
		return nil, err
	}
	return messages, nil
}

func (e *Execution) prepareWrapUpRequest(execution agentgo.ModelExecution) {
	if !e.turns.WrapUpIssued() || len(e.wrapUpAllowed) == 0 {
		return
	}
	// Physical retries preserve the logical turn. Do not alter tools or
	// tool_choice to express the mode: both can invalidate provider caches.
	if execution.Attempt <= 1 {
		e.wrapUpRequestCount.Add(1)
	}
	if e.wrapUpRequestCount.Load() > 1 {
		e.wrapUpFinalTurnGranted.Store(true)
	}
}

func (e *Execution) finalWrapUpPrompt() string {
	if e.naturalCompletion {
		return "Final completion turn. Investigation is closed. Finish now without another tool call."
	}
	return "Final completion turn. Do not investigate or submit more results. " + e.completionPrompt
}

func (e *Execution) wrapUpToolAllowed(name string) bool {
	if e.wrapUpRequestCount.Load() > 1 {
		return e.completionTool != "" && name == e.completionTool
	}
	return e.wrapUpAllowed[name]
}

func (e *Execution) shouldStopAfterTool(name string) bool {
	if name == e.completionTool && e.completed.Load() {
		return true
	}
	if !e.turns.WrapUpIssued() {
		return false
	}
	if e.naturalCompletion && e.wrapUpAllowed[name] {
		return true
	}
	// A blocked investigation call, or an invalid completion call during
	// wrap-up, should immediately enter the single corrective final turn.
	return name == e.completionTool || (len(e.wrapUpAllowed) > 0 && !e.wrapUpToolAllowed(name))
}

func (e *Execution) stopGuard(_ context.Context, stop agentgo.StopInfo) agentgo.StopDecision {
	if e.completed.Load() {
		return agentgo.StopDecision{Allow: true}
	}
	if e.naturalCompletion {
		if stop.Trigger == agentgo.StopTriggerEndTurn || e.wrapUpResultAccepted.Load() {
			return agentgo.StopDecision{Allow: true}
		}
	}
	if !e.turns.WrapUpIssued() {
		return agentgo.StopDecision{InjectMessage: e.completionPrompt}
	}
	// Expiry while a call is in flight has not spent the first wrap-up turn.
	if e.turns.takeReminder() {
		return agentgo.StopDecision{InjectMessage: e.spec.WrapUpPrompt}
	}
	if e.wrapUpFinalTurnGranted.CompareAndSwap(false, true) {
		return agentgo.StopDecision{InjectMessage: e.spec.WrapUpPrompt + "\n" + e.finalWrapUpPrompt()}
	}
	e.wrapUpForcedStop.Store(true)
	return agentgo.StopDecision{Allow: true}
}

func (e *Execution) toolResultMessage(call agentgo.ToolCall, result agentgo.ToolResult) agentgo.AgentMessage {
	if message, ok := result.Details.(agentgo.AgentMessage); ok {
		return message
	}
	return decodeToolMessage(call, result)
}

func decodeToolMessage(call agentgo.ToolCall, result agentgo.ToolResult) agentgo.AgentMessage {
	var args map[string]any
	_ = json.Unmarshal(call.Args, &args)
	decoded := msg.FromLLM(msg.LLMToolResult{
		Tool: call.Name, ToolCallID: call.ID, Arguments: args,
		Content: string(result.Content), IsError: result.IsError, Timestamp: time.Now(),
	})
	return decoded
}

func (e *Execution) appendContext(message agentgo.AgentMessage) error {
	e.contextMu.Lock()
	defer e.contextMu.Unlock()
	e.contextMessages = append(e.contextMessages, message)
	return nil
}

func (e *Execution) replaceContext(result agentgo.ContextCommitResult) error {
	e.contextMu.Lock()
	defer e.contextMu.Unlock()
	e.contextMessages = append([]agentgo.AgentMessage(nil), result.Messages...)
	return nil
}

func (e *Execution) contextSnapshot() []agentgo.AgentMessage {
	e.contextMu.Lock()
	defer e.contextMu.Unlock()
	return append([]agentgo.AgentMessage(nil), e.contextMessages...)
}

func (e *Execution) toolMiddleware() agentgo.ToolMiddleware {
	return func(ctx context.Context, execution agentgo.ToolExecution, next agentgo.ToolExecuteFunc) (agentgo.ToolResult, error) {
		call := execution.Call
		started := time.Now()
		defer func() {
			e.recorder.finishToolExecution(call.ID, time.Since(started))
		}()
		e.turns.checkTime(ctx)
		if e.turns.WrapUpIssued() && len(e.wrapUpAllowed) > 0 && !e.wrapUpToolAllowed(call.Name) {
			guidance := "Investigation is closed. Do not repeat results already accepted. Submit only supported results that have not yet been accepted. " + e.completionPrompt
			if e.wrapUpRequestCount.Load() > 1 || e.naturalCompletion {
				guidance = e.finalWrapUpPrompt()
			}
			if e.wrapUpRequestCount.Load() == 0 {
				guidance = e.spec.WrapUpPrompt
			}
			return handledToolResult(call, json.RawMessage(guidance)), nil
		}
		if call.Name == e.completionTool && e.spec.CompletionCheck != nil {
			complete, guidance := e.spec.CompletionCheck(ctx)
			if !complete {
				if guidance == "" {
					guidance = e.completionPrompt
				}
				return handledToolResult(call, json.RawMessage(guidance)), nil
			}
		}
		var args map[string]any
		if err := json.Unmarshal(call.Args, &args); err != nil {
			return next(ctx, execution)
		}
		execute := func(raw json.RawMessage, parsed map[string]any) (agentgo.ToolResult, error) {
			if e.spec.ToolHandler == nil {
				execution.Call.Args = raw
				return next(ctx, execution)
			}
			recorded := e.recorder.call(call.ID)
			requestCall := call
			requestCall.Args = raw
			checkpoint, handled := e.spec.ToolHandler.HandleTool(ctx, ToolRequest{
				Scope: e.spec.Scope,
				Tool:  tool.OfName(call.Name),
				Call:  requestCall,
				Args:  parsed,
				Alias: recorded.alias,
			})
			if !handled {
				execution.Call.Args = raw
				return next(ctx, execution)
			}
			if checkpoint.Completed {
				if call.Name == e.completionTool {
					e.completed.Store(true)
				}
				if e.naturalCompletion && e.turns.WrapUpIssued() && e.wrapUpAllowed[call.Name] {
					e.wrapUpResultAccepted.Store(true)
				}
				if checkpoint.Data != "" {
					return handledToolResult(call, json.RawMessage(checkpoint.Data)), nil
				}
				return handledToolResult(call, json.RawMessage("Task completed successfully.")), nil
			}
			return handledToolResult(call, json.RawMessage(checkpoint.Data)), nil
		}

		// +why=`A child tool returns data to its script, which cannot read source from the model transcript`
		if call.Name != tool.FileRead.Name() || execution.ParentID != "" {
			return execute(call.Args, args)
		}
		requests, err := tool.ParseFileReadRequests(args)
		if err != nil {
			return execute(call.Args, args)
		}
		results := make([]string, len(requests))
		remaining := make([]tool.FileReadRequest, 0, len(requests))
		positions := make([]int, 0, len(requests))
		for i, request := range requests {
			if result, covered := e.contextManager.coveredFileRead(request); covered {
				results[i] = result
				continue
			}
			remaining = append(remaining, request)
			positions = append(positions, i)
		}
		if len(remaining) == 0 {
			return handledToolResult(call, json.RawMessage(tool.EncodeFileReadResults(results))), nil
		}
		subset := tool.FileReadArgs(remaining)
		raw, _ := json.Marshal(subset)
		response, err := execute(raw, subset)
		if err != nil || len(remaining) == len(requests) {
			return response, err
		}
		fresh, ok := tool.DecodeFileReadResults(string(response.Content))
		if !ok || len(fresh) != len(remaining) {
			return response, nil
		}
		for i, result := range fresh {
			results[positions[i]] = result
		}
		response.Content = json.RawMessage(tool.EncodeFileReadResults(results))
		return response, nil
	}
}

func handledToolResult(call agentgo.ToolCall, content json.RawMessage) agentgo.ToolResult {
	return agentgo.ToolResult{
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Content:    content,
	}
}

func (e *Execution) finish(ctx context.Context) (ExecutionResult, error) {
	result := ExecutionResult{Usage: e.recorder.Usage()}
	if e.summary != nil {
		result.Turns = e.summary.TurnCount
		result.ToolCalls = e.summary.ToolCalls
		result.ToolErrors = e.summary.ToolErrors
	}
	if e.completed.Load() && e.summary != nil && e.summary.EndReason == agentgo.EndReasonStop {
		result.State = OutcomeCompleted
		return result, nil
	}
	if e.wrapUpForcedStop.Load() {
		result.State = OutcomeTruncated
		result.Reason = "wrap-up completion not submitted"
		return result, nil
	}
	if e.naturalCompletion && e.summary != nil && e.summary.EndReason == agentgo.EndReasonStop {
		result.State = OutcomeCompleted
		return result, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		result.State = OutcomeTimeout
		result.Reason = context.DeadlineExceeded.Error()
		return result, ctx.Err()
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		result.State = OutcomeAborted
		result.Reason = context.Canceled.Error()
		return result, ctx.Err()
	}
	if e.summary != nil && (e.summary.EndReason == agentgo.EndReasonMaxTurns || e.summary.EndReason == agentgo.EndReasonLength) {
		result.State = OutcomeTruncated
		result.Reason = string(e.summary.EndReason)
		return result, nil
	}
	if errors.Is(e.runErr, agentgo.ErrOutputTruncated) {
		result.State = OutcomeTruncated
		result.Reason = string(agentgo.EndReasonLength)
		return result, nil
	}
	if errors.Is(e.runErr, llm.ErrTokenBudget) {
		result.State = OutcomeTruncated
		result.Reason = llm.ErrTokenBudget.Error()
		return result, nil
	}
	if errors.Is(e.runErr, compactor.ErrBudget) || errors.Is(e.runErr, agentgo.ErrContextBudgetExceeded) {
		result.State = OutcomeTruncated
		result.Reason = e.runErr.Error()
		return result, nil
	}
	if e.runErr != nil {
		result.State = OutcomeLLMError
		result.Reason = e.runErr.Error()
		return result, e.runErr
	}
	if e.summary == nil {
		err := fmt.Errorf("harness: agentgo ended without a run summary")
		result.State = OutcomeLLMError
		result.Reason = err.Error()
		return result, err
	}

	result.State = OutcomeTruncated
	result.Reason = string(e.summary.EndReason)
	return result, nil
}

type adaptedTool struct {
	def      llm.FunctionDef
	provider tool.Provider
}

// ProviderTool binds a configured schema to the same provider for direct and grouped calls.
func ProviderTool(def llm.FunctionDef, provider tool.Provider) agentgo.Tool {
	return adaptedTool{def: normalizedToolDef(def), provider: provider}
}

func (t adaptedTool) Name() string           { return t.def.Name }
func (t adaptedTool) Description() string    { return t.def.Description }
func (t adaptedTool) Schema() map[string]any { return t.def.Parameters }
func (t adaptedTool) Execute(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if t.provider == nil {
		return json.RawMessage(tool.NotAvailableMsg), nil
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("parse %s arguments: %w", t.def.Name, err)
	}
	result, err := t.provider.Execute(ctx, args)
	return json.RawMessage(result), err
}

type taskDoneTool struct {
	def       llm.FunctionDef
	completed *atomic.Bool
}

func (t taskDoneTool) Name() string           { return tool.TaskDone.Name() }
func (t taskDoneTool) Description() string    { return t.def.Description }
func (t taskDoneTool) Schema() map[string]any { return t.def.Parameters }
func (t taskDoneTool) Execute(context.Context, json.RawMessage) (json.RawMessage, error) {
	t.completed.Store(true)
	return json.RawMessage("Task completed successfully."), nil
}

func adaptTools(
	defs []llm.ToolDef,
	registry *tool.Registry,
	completed *atomic.Bool,
	completionTool string,
) []agentgo.Tool {
	out := make([]agentgo.Tool, 0, len(defs)+1)
	hasTaskDone := false
	for _, def := range defs {
		if def.Function.Name == tool.TaskDone.Name() && completionTool == tool.TaskDone.Name() {
			hasTaskDone = true
			out = append(out, taskDoneTool{def: normalizedToolDef(def.Function), completed: completed})
			continue
		}
		var provider tool.Provider
		if registry != nil {
			provider, _ = registry.Get(def.Function.Name)
		}
		out = append(out, ProviderTool(def.Function, provider))
	}
	if completionTool == tool.TaskDone.Name() && !hasTaskDone {
		out = append(out, taskDoneTool{
			def: normalizedToolDef(llm.FunctionDef{
				Name:        tool.TaskDone.Name(),
				Description: "Signal that the current task is complete.",
			}),
			completed: completed,
		})
	}
	return out
}

func hasToolDef(defs []llm.ToolDef, name string) bool {
	for _, def := range defs {
		if def.Function.Name == name {
			return true
		}
	}
	return false
}

func normalizedToolDef(def llm.FunctionDef) llm.FunctionDef {
	if def.Parameters == nil {
		def.Parameters = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	return def
}

func (e *Execution) recordingError(err error) {
	if err == nil || e.recordingErr != nil {
		return
	}
	e.recordingErr = err
	telemetry.ReportRecordingError(fmt.Errorf("execution %s session: %w", e.id, err))
	if e.spec.Session != nil {
		e.spec.Session.WriteArtifact("recording_gap", map[string]any{"execution_id": e.id, "error": err.Error()})
	}
}
func (e *Execution) openSession(session *LoopSession) {
	if session.local == nil {
		var err error
		session.local, session.path, err = e.spec.Session.OpenLoop("", e.spec.SessionCodecOptions...)
		e.recordingError(err)
	}
	e.localSession, e.sessionPath = session.local, session.path
}
func (e *Execution) beginRun() {
	if e.localSession == nil || e.recordingErr != nil {
		return
	}
	var err error
	e.localRun, err = e.localSession.BeginRun()
	e.recordingError(err)
}
func (e *Execution) closeRun() {
	if e.localRun != nil {
		e.recordingError(e.localRun.Close())
		e.localRun = nil
	}
}
func (e *Execution) runID() string {
	if e.localRun != nil {
		return e.localRun.ID()
	}
	return e.id
}
func (e *Execution) bindRun(timing *executionOperations) {
	if timing == nil {
		return
	}
	timing.runID = e.runID()
	timing.run = e.localRun
	clear(timing.parents)
}

// CCR tools return human-readable bytes as well as JSON. Preserve those bytes
// as a JSON string in the Session envelope without changing runtime tool data.
func recordableEvent(event agentgo.Event) agentgo.Event {
	if event.ToolResult != nil {
		result := *event.ToolResult
		if len(result.Content) > 0 && !json.Valid(result.Content) {
			result.Content, _ = json.Marshal(string(result.Content))
		}
		event.ToolResult = &result
	}
	return event
}
