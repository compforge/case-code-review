package harness

import (
	"context"
	"sync"

	"github.com/compforge/agentgo"
	agentcontext "github.com/compforge/agentgo/context"
	"github.com/qiankunli/case-code-review/internal/recording/operation"
	"github.com/qiankunli/case-code-review/internal/telemetry"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
)

// consumeRun keeps speculative work within the Run that supplies its model
// executor and recording coordinates. A continuation receives a fresh worker.
//
// +spec=`Cancel and drain background summaries before closing the native Run or reading final usage`
// +link=component://docs/harness.md
func (e *Execution) consumeRun(ctx context.Context, timing *executionOperations, runID string, config agentgo.LoopConfig, start func(agentgo.LoopConfig) <-chan agentgo.Event) agentgo.Event {
	if config.CompactAt <= 0 {
		return e.consumeLoop(start(config), timing, runID)
	}

	ctx, cancel := context.WithCancel(ctx)
	policy := &backgroundContextCompactor{policy: e.contextManager.compactor}
	run := e.localRun
	var recordErr error
	policy.executor = e.newModelExecutor(timing, func(event agentgo.Event) {
		if run != nil && recordErr == nil {
			recordErr = run.Record(recordableEvent(event))
		}
		timing.observe(event)
	})
	config.BackgroundCompaction = agentgo.NewBackgroundCompaction(ctx, policy)
	end := e.consumeLoop(start(config), timing, runID)
	cancel()
	policy.mu.Lock()
	defer policy.mu.Unlock()
	e.recordingError(recordErr)
	return end
}

type backgroundContextCompactor struct {
	mu       sync.Mutex
	policy   agentgo.Compactor
	executor *agentgo.ModelExecutor
}

func (c *backgroundContextCompactor) Compact(ctx context.Context, input agentgo.CompactInput, reason agentgo.CompactReason) (*agentgo.HistoryReplacement, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	input.ModelExecutor = c.executor
	return c.policy.Compact(ctx, input, reason)
}

// newContextCompactor wires CCR policy to AgentGo's context engine.
func newContextCompactor(spec ExecutionSpec, model agentgo.ChatModel, window, reserve int) agentcontext.Compactor {
	return &compactor.ZoneCompactor{
		KeepRecentTokens: max(window/4, 1), LimitTokens: window - reserve, Window: window, EvictFiles: spec.FileEvictEnabled, Observe: recordZoneCompaction,
		Summary: agentcontext.NewSummaryCompactor(agentcontext.FullSummaryConfig{Model: model, ContextWindow: window, ReserveTokens: reserve, KeepRecentTokens: 1, SystemPrompt: spec.CompressionSystemPrompt, SummaryPrompt: spec.CompressionPrompt}),
	}
}

func recordZoneCompaction(ctx context.Context, report compactor.Report) {
	ref, ok := operation.FromContext(ctx)
	if !ok {
		return
	}
	_, stage := telemetry.BeginOperation(ctx, "context.zones", operation.WithParent(ref.OperationID), operation.WithStartTime(report.Started), operation.WithAttributes(
		operation.Attribute{Key: "fixed", Value: report.Fixed},
		operation.Attribute{Key: "active", Value: report.Active},
		operation.Attribute{Key: "history", Value: report.History},
		operation.Attribute{Key: "tokens_before", Value: report.Before},
		operation.Attribute{Key: "tokens_target", Value: report.Target},
	))
	telemetry.EndOperation(ctx, stage, report.Err, operation.WithEndTime(report.Started.Add(report.Duration)), operation.WithEndAttributes(
		operation.Attribute{Key: "tokens_after", Value: report.After},
		operation.Attribute{Key: "strategies", Value: report.Stages},
		operation.Attribute{Key: "target_met", Value: report.After <= report.Target},
	))
}
