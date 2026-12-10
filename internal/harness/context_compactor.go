package harness

import (
	"context"

	"github.com/compforge/agentgo"
	agentcontext "github.com/compforge/agentgo/context"
	"github.com/qiankunli/case-code-review/internal/recording/operation"
	"github.com/qiankunli/case-code-review/internal/telemetry"

	"github.com/qiankunli/case-code-review/internal/harness/compactor"
)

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
