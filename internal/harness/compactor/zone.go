// Package compactor owns CCR's context retention and compression policies.
package compactor

import (
	"context"
	"errors"
	"fmt"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
	memory "github.com/qiankunli/case-code-review/internal/transcript/memory"
)

var ErrBudget = errors.New("context compaction cannot meet token budget")

type ZoneStats struct {
	Messages int
	Tokens   int
}

// Report contains estimates, never provider usage or source text. Observe runs
// for failed attempts too; only a successful Compact result may be committed.
type Report struct {
	Started                time.Time
	Duration               time.Duration
	Fixed, Active, History ZoneStats
	Before, After, Target  int
	Stages                 []string
	Err                    error
}

// ZoneCompactor owns review boundaries. The summary model sees only the prefix up to the protected tail.
type ZoneCompactor struct {
	KeepRecentTokens int
	LimitTokens      int
	Window           int
	Summary          chat.Compactor
	EvictFiles       bool
	Observe          func(context.Context, Report)
}

func (c *ZoneCompactor) Compact(ctx context.Context, input chat.CompactInput, reason chat.CompactReason) (change *chat.HistoryReplacement, err error) {
	messages := input.Messages
	report := Report{Started: time.Now(), Before: memory.EstimateTotal(messages), Target: c.LimitTokens}
	if input.RequestTokens != nil {
		report.Before = *input.RequestTokens
	}
	report.After = report.Before
	defer func() {
		report.Duration, report.Err = time.Since(report.Started), err
		if c.Observe != nil {
			c.Observe(ctx, report)
		}
	}()
	if err := validateTools(messages); err != nil {
		return nil, err
	}
	parts := partition(messages, c.KeepRecentTokens)
	for _, part := range parts {
		stats := &report.History
		switch part.zone {
		case fixed:
			stats = &report.Fixed
		case active:
			stats = &report.Active
		}
		stats.Messages += len(part.messages)
		stats.Tokens += memory.EstimateTotal(part.messages)
	}
	start := 0
	for _, part := range parts {
		end := start + len(part.messages)
		if part.zone == history {
			if c.EvictFiles && report.Active.Messages == 0 {
				change = evictPreload(messages[start:end], start, report.Before-c.LimitTokens)
			}
			if change == nil && c.Summary != nil {
				change, err = c.summarize(ctx, input, reason, start, end)
				if err != nil {
					return nil, err
				}
			}
			if change != nil {
				if _, err := change.Apply(messages); err != nil {
					return nil, err
				}
				saved := memory.EstimateTotal(messages[change.Start:change.End]) - memory.EstimateTotal(change.Messages)
				if saved <= 0 {
					change = nil
					start = end
					continue
				}
				report.After = max(0, report.Before-saved)
				if change.Summarized {
					report.Stages = []string{"summary"}
				} else {
					report.Stages = []string{"file_evict"}
				}
				return change, nil
			}
		}
		start = end
	}
	if reason == chat.CompactReasonOverflow || (c.Window > 0 && report.Before >= c.Window) {
		return nil, fmt.Errorf("%w: protected review context has no reducible history (input=%d window=%d)", ErrBudget, report.Before, c.Window)
	}
	return nil, nil
}

// Only the eligible zone may be replaced. The prefix builder also keeps preceding anchors.
func (c *ZoneCompactor) summarize(ctx context.Context, input chat.CompactInput, reason chat.CompactReason, start, end int) (*chat.HistoryReplacement, error) {
	scope := input
	scope.Messages = input.Messages[start:end]
	if build := input.BuildRequest; build != nil {
		scope.BuildRequest = func(ctx context.Context, prefix []chat.AgentMessage) (chat.LLMRequest, error) {
			return build(ctx, input.Messages[:start+len(prefix)])
		}
	}
	change, err := c.Summary.Compact(ctx, scope, reason)
	if err != nil || change == nil {
		return nil, err
	}
	if change.Start < 0 || change.End > end-start {
		return nil, fmt.Errorf("summary crosses protected review history")
	}
	change.Start += start
	change.End += start
	return change, nil
}

// evictPreload selects the least important reconstructible preload before the
// first assistant round. Required review material was excluded by partition.
func evictPreload(messages []chat.AgentMessage, offset, deficit int) *chat.HistoryReplacement {
	var change *chat.HistoryReplacement
	var priority int
	for i, message := range messages {
		source, ok := message.(interface {
			Priority() int
			Compact(float64) (chat.AgentMessage, float64)
		})
		if !ok || change != nil && source.Priority() >= priority {
			continue
		}
		before := memory.EstimateTokens(message)
		raw := memory.EstimateTokens(message.Raw())
		if raw == 0 || message.GetRole() == chat.RoleTool || message.HasToolCalls() {
			continue
		}
		next, _ := source.Compact(float64(max(0, before-max(1, deficit))) / float64(raw))
		if next != nil && memory.EstimateTokens(next) < before {
			change = &chat.HistoryReplacement{Start: offset + i, End: offset + i + 1, Messages: []chat.AgentMessage{next}}
			priority = source.Priority()
		}
	}
	return change
}
