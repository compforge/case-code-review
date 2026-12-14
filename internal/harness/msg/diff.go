package msg

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// DiffArtifact preserves change semantics and exact source observations.
// This immutable payload is CCR policy, independent of tool execution.
type DiffArtifact struct {
	Paths   []string         `codec:"paths"`
	Text    string           `codec:"text"`
	Sources []SourceArtifact `codec:"sources"`
}

func (d DiffArtifact) ID() string {
	encoded, _ := json.Marshal(d)
	return fmt.Sprintf("diff:%x", sha256.Sum256(encoded))
}
func (DiffArtifact) Kind() string { return "diff" }

// ConfigureReviewSource makes a task's primary diff required evidence. Exact
// hunk observations can cover later source reads without discarding +/- syntax.
func (d *Diff) ConfigureReviewSource(sources []SourceArtifact) *Diff {
	d.sources = append([]SourceArtifact(nil), sources...)
	d.required = true
	return d
}
func (d Diff) RequiredMaterial() bool { return d.required }
func (d Diff) MaterialArtifact() chat.Artifact {
	return DiffArtifact{Paths: d.Paths, Text: d.Content, Sources: d.sources}
}
func (d Diff) MaterialReference() string                    { return d.Label }
func (d Diff) MaterialVisible() bool                        { return false } // Change syntax remains explicit.
func (d Diff) WithMaterialReference(string) MaterialMessage { return d }
func (d Diff) ContextItems() []chat.ContextItem {
	representation := "full"
	if d.representation != diffFull {
		representation = "reference"
	}
	return []chat.ContextItem{{ContextKey: chat.ContextKey{Kind: "diff", Identity: d.MaterialArtifact().ID()}, Representation: representation, Ref: d.Label}}
}

func (Diff) MaterialKind() string { return "diff" }
