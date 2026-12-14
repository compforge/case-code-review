package memory

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
	"github.com/qiankunli/case-code-review/internal/transcript/codec"
)

type Compactor = chat.Compactor
type EngineConfig struct {
	ContextWindow, ReserveTokens int
	Compactor                    chat.Compactor
}
type ContextEngine struct{ EngineConfig }

func NewEngine(c EngineConfig) *ContextEngine { return &ContextEngine{c} }
func (e *ContextEngine) Compact(ctx context.Context, in chat.CompactInput, reason chat.CompactReason) (chat.ContextCommitResult, error) {
	u := EstimateContextTokens(in.Messages)
	out := chat.ContextCommitResult{Messages: in.Messages, Usage: &u}
	before := u.Tokens
	if in.RequestTokens != nil {
		before = *in.RequestTokens
	}
	if reason == chat.CompactReasonThreshold && before < e.ContextWindow-e.ReserveTokens {
		return out, nil
	}
	change, err := e.Compactor.Compact(ctx, in, reason)
	if err != nil || change == nil {
		return out, err
	}
	next, err := change.Apply(in.Messages)
	if err != nil {
		return out, err
	}
	out.Messages = InvalidateUsage(next)
	out.Changed = true
	after := EstimateContextTokens(out.Messages)
	out.Usage = &after
	out.Compaction = &chat.CompactionInfo{Reason: reason, TokensBefore: before, TokensAfter: after.Tokens, MessagesBefore: len(in.Messages), MessagesAfter: len(next), Summarized: change.Summarized}
	return out, nil
}

type ContextSummary struct {
	chat.Message `codec:"message"`
	RawMessages  []chat.AgentMessage `codec:"raw"`
}

func (m ContextSummary) Raw() chat.AgentMessage { return m }
func CodecOptions() []codec.Option {
	return []codec.Option{codec.Type[ContextSummary]("ccr.summary.v2")}
}

type FullSummaryConfig struct {
	Model                        chat.ChatModel
	ContextWindow, ReserveTokens int
	SystemPrompt, SummaryPrompt  string
}

func NewSummaryCompactor(c FullSummaryConfig) *FullSummaryConfig { return &c }
func (c *FullSummaryConfig) Compact(ctx context.Context, in chat.CompactInput, _ chat.CompactReason) (*chat.HistoryReplacement, error) {
	end := len(in.Messages)
	if end <= 0 {
		return nil, nil
	}
	history := in.Messages[:end]
	raw := make([]chat.AgentMessage, len(history))
	for i, item := range history {
		raw[i] = item.Raw()
	}
	source := chat.ToMessages(raw)
	req := chat.LLMRequest{Messages: source}
	if in.BuildRequest != nil {
		var err error
		req, err = in.BuildRequest(ctx, history)
		if err != nil {
			return nil, err
		}
	}
	// A projected prefix may contain stubs. Keep the source represented by
	// the interval being replaced, even if it is absent from the provider view.
	if len(req.Messages) < len(source) || !reflect.DeepEqual(req.Messages[len(req.Messages)-len(source):], source) {
		req.Messages = source
	}
	req.Tools = nil
	reserve := c.ReserveTokens
	if reserve == 0 {
		reserve = 1024
	}
	if c.ContextWindow > 0 {
		reserve = min(reserve, max(1, c.ContextWindow/2))
	}
	req.Config = &chat.CallConfig{ThinkingLevel: "off", MaxTokens: max(1, 4*reserve/5)}
	if c.SystemPrompt != "" {
		req.Messages = append([]chat.Message{chat.SystemMsg(c.SystemPrompt)}, req.Messages...)
	}
	prompt := c.SummaryPrompt
	if prompt == "" {
		prompt = "Summarize the review so far. Preserve confirmed facts, source locations, pending questions and decisions. Do not call tools."
	}
	prompt = fmt.Sprintf("Summarize only the last %d history messages. %s", len(source), prompt)
	req.Messages = append(req.Messages, chat.UserMsg(prompt))
	parent, _ := chat.ExecutionFromContext(ctx)
	coord := chat.Execution{Kind: chat.ExecutionKindModel, ParentID: parent.ID, TurnIndex: parent.TurnIndex, ID: parent.ID + "-summary", Attempt: 1}
	executor := in.ModelExecutor
	if executor == nil {
		executor = chat.NewModelExecutor(chat.ModelExecutorConfig{})
	}
	result, err := executor.Call(ctx, c.Model, chat.ModelExecution{Execution: coord, Request: req, Artifacts: in.Artifacts})
	if err != nil {
		return nil, fmt.Errorf("summarize review history: %w", err)
	}
	if result.Message.StopReason == chat.StopReasonLength {
		return nil, chat.ErrOutputTruncated
	}
	text := strings.TrimSpace(result.Message.TextContent())
	if text == "" || result.Message.HasToolCalls() || result.Message.StopReason != "" && result.Message.StopReason != chat.StopReasonStop {
		return nil, fmt.Errorf("invalid history summary (%s)", result.Message.StopReason)
	}
	m := chat.UserMsg(text)

	summary := ContextSummary{Message: m, RawMessages: raw}
	return &chat.HistoryReplacement{End: end, Messages: []chat.AgentMessage{summary}, Summarized: true}, nil
}
