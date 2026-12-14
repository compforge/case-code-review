package transcript

import (
	"context"
	"errors"
	"slices"
)

type CompactReason string

const (
	CompactReasonManual    CompactReason = "manual"
	CompactReasonOverflow  CompactReason = "overflow"
	CompactReasonThreshold CompactReason = "threshold"
)

type ContextKey struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
}

type ContextItem struct {
	ContextKey
	Representation string `json:"representation"`
	Reason         string `json:"reason,omitempty"`
	Ref            string `json:"ref,omitempty"`
}

type CompactionInfo struct {
	Reason         CompactReason
	Committed      bool
	TokensBefore   int
	TokensAfter    int
	MessagesBefore int
	MessagesAfter  int
	Summarized     bool
}

type ContextUsage struct {
	Tokens         int     `json:"tokens"`
	ContextWindow  int     `json:"context_window"`
	Percent        float64 `json:"percent"`
	UsageTokens    int     `json:"usage_tokens"`
	TrailingTokens int     `json:"trailing_tokens"`
}

type Artifact interface {
	ID() string
	Kind() string
}

type ArtifactManager interface {
	AddArtifact(artifact Artifact, overwrite bool) error
	GetArtifact(id string) (Artifact, bool)
	ListArtifacts() []Artifact
	DeleteArtifact(id string) bool
}

type ArtifactReader interface {
	GetArtifact(string) (Artifact, bool)
	ListArtifacts() []Artifact
}

type ProjectInput struct {
	Messages  []AgentMessage
	Artifacts ArtifactReader
}

type HistoryReplacement struct {
	Start, End int
	Summarized bool
	Messages   []AgentMessage
}

var ErrArtifactExists = errors.New("artifact exists")

type ContextSnapshot struct {
	Scope                              string
	Usage, BaselineUsage               *ContextUsage
	TranscriptMessages, ActiveMessages int
}
type CompactInput struct {
	// Prefix is projected for context but never replaced by the summary.
	Prefix        []AgentMessage
	Messages      []AgentMessage
	Artifacts     ArtifactManager
	RequestTokens *int
	ProjectPrefix func(context.Context, []AgentMessage) ([]Message, error)
	ModelExecutor *ModelExecutor
}
type Compactor interface {
	Compact(context.Context, CompactInput, CompactReason) (*HistoryReplacement, error)
}
type ContextCommitResult struct {
	Messages   []AgentMessage
	Changed    bool
	Usage      *ContextUsage
	Compaction *CompactionInfo
}

func (change *HistoryReplacement) Apply(messages []AgentMessage) ([]AgentMessage, error) {
	if change.Start < 0 || change.End > len(messages) || change.Start >= change.End {
		return nil, errors.New("invalid compaction bounds")
	}
	return slices.Concat(messages[:change.Start], change.Messages, messages[change.End:]), nil
}
func CollectContextItems(messages []AgentMessage) (items []ContextItem) {
	for _, m := range messages {
		if p, ok := m.(interface{ ContextItems() []ContextItem }); ok {
			items = append(items, p.ContextItems()...)
		}
	}
	return
}
