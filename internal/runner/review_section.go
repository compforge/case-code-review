package runner

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +spec=Rules and contracts stay with the active task. Navigation can shrink independently without changing the original Unit or its diff.
// +link=component://docs/unit-model.md
type reviewSection struct {
	Kind      string
	Body      string
	Reference bool
	Timestamp time.Time
}

func (input reviewInput) sections(repoMap string) []chat.AgentMessage {
	var out []chat.AgentMessage
	for _, s := range []reviewSection{
		{Kind: "rule", Body: input.rules},
		{Kind: "spec", Body: input.specCases},
		{Kind: "unit_dependencies", Body: input.dependencies},
		{Kind: "project_context", Body: input.projectContext},
		{Kind: "see_also", Body: input.seeAlso},
		{Kind: "other_changed_files", Body: input.changeFiles},
		{Kind: "repo_map", Body: repoMap},
		{Kind: "usage_sites", Body: input.usageSites},
	} {
		if strings.TrimSpace(s.Body) != "" {
			s.Timestamp = time.Now()
			out = append(out, s)
		}
	}
	return out
}

func (s reviewSection) MaterialKind() string    { return s.Kind }
func (s reviewSection) RequiredMaterial() bool  { return s.Kind == "rule" || s.Kind == "spec" }
func (s reviewSection) GetTimestamp() time.Time { return s.Timestamp }
func (s reviewSection) GetRole() chat.Role      { return chat.RoleUser }
func (s reviewSection) ThinkingContent() string { return "" }
func (s reviewSection) HasToolCalls() bool      { return false }
func (s reviewSection) TextContent() string {
	if s.Reference {
		return "[" + s.Kind + " omitted during compaction. Verify relevant details with repository tools.]"
	}
	return "<" + s.Kind + ">\n" + s.Body + "\n</" + s.Kind + ">"
}
func (s reviewSection) ToMessage() (chat.Message, bool) {
	m := chat.UserMsg(s.TextContent())
	m.Timestamp = s.Timestamp
	return m, true
}
func (s reviewSection) Raw() chat.AgentMessage {
	s.Reference = false
	return s
}
func (s reviewSection) Priority() int {
	if s.Kind == "unit_dependencies" {
		return 10
	}
	return 0
}
func (s reviewSection) Compact(expect float64) (chat.AgentMessage, float64) {
	if s.RequiredMaterial() || expect >= 1 && !s.Reference {
		return s, 1
	}
	raw := chat.EstimateTokens(s.Raw())
	s.Reference = true
	reduced := chat.EstimateTokens(s)
	if reduced >= raw {
		return s.Raw(), 1
	}
	return s, float64(reduced) / float64(raw)
}
func (s reviewSection) ContextItems() []chat.ContextItem {
	view := "full"
	if s.Reference {
		view = "reference"
	}
	return []chat.ContextItem{{ContextKey: chat.ContextKey{Kind: s.Kind, Identity: fmt.Sprintf("%s:%x", s.Kind, sha256.Sum256([]byte(s.Body)))}, Representation: view}}
}
