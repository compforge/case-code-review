package runner

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
	"github.com/qiankunli/case-code-review/internal/transcript/codec"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/unit"
)

// ClueArtifact identifies reusable prose. References and relation labels
// belong to each message: identical prose can support several source identities
// without repeating its body. Snapshot provenance belongs to each occurrence,
// not the reusable prose; different bodies always retain different identities.
type ClueArtifact struct {
	ClueKind unit.ClueKind `codec:"clue_kind"`
	Text     string        `codec:"text"`
}

func (d ClueArtifact) ID() string {
	encoded, _ := json.Marshal(d)
	return fmt.Sprintf("clue:%x", sha256.Sum256(encoded))
}
func (ClueArtifact) Kind() string { return "clue" }

// ClueMessage is the review-domain projection of a Clue. It owns retention
// policy; Harness only sees the material projection capability.
type ClueMessage struct {
	unit.Clue
	timestamp   time.Time
	label       string
	reference   bool
	duplicateOf string // request-local; recomputed after every context rewrite
}

func NewClueMessage(clue unit.Clue) *ClueMessage {
	return &ClueMessage{Clue: clue, timestamp: time.Now(), label: string(clue.Relation)}
}
func (d *ClueMessage) MaterialKind() string    { return string(d.Kind) }
func (d *ClueMessage) GetTimestamp() time.Time { return d.timestamp }
func (d *ClueMessage) MaterialArtifact() chat.Artifact {
	if d.Text == "" {
		return nil
	}
	return ClueArtifact{ClueKind: d.Kind, Text: d.Text}
}
func (d *ClueMessage) MaterialReference() string {
	ref := d.Ref
	if d.Snapshot != "" {
		ref += " (before " + d.Snapshot + ")"
	}
	return ref
}
func (d *ClueMessage) MaterialVisible() bool {
	// Only docstrings currently have a body-reuse policy. Other clues retain
	// their full contract, rule or finding until a domain policy is defined.
	return d.Kind == unit.ClueDoc && !d.reference && d.duplicateOf == "" && d.Text != ""
}
func (d *ClueMessage) WithMaterialReference(ref string) msg.MaterialMessage {
	copy := *d
	copy.duplicateOf = ref
	return &copy
}

var _ msg.MaterialMessage = (*ClueMessage)(nil)

func (d *ClueMessage) render() chat.Message {
	header := "Clue (" + string(d.Kind) + "): " + d.MaterialReference()
	if d.label != "" {
		header += " — " + strings.TrimSpace(d.label)
	}
	body := d.Text
	if d.reference {
		body = "[Compacted to a reference; retrieve the source document if needed.]"
	}
	if d.duplicateOf != "" {
		body = "[Same body: " + d.duplicateOf + "]"
	}
	return chat.Message{Role: chat.RoleUser, Content: []chat.ContentBlock{chat.TextBlock(header + "\n" + body)}}
}
func (d *ClueMessage) GetRole() chat.Role      { return chat.RoleUser }
func (d *ClueMessage) TextContent() string     { return d.render().TextContent() }
func (d *ClueMessage) ThinkingContent() string { return "" }
func (d *ClueMessage) HasToolCalls() bool      { return false }
func (d *ClueMessage) ToMessage() (chat.Message, bool) {
	message := d.render()
	message.Timestamp = d.timestamp
	return message, true
}
func (d *ClueMessage) Raw() chat.AgentMessage {
	copy := *d
	copy.reference = false
	copy.duplicateOf = ""
	return &copy
}
func (d *ClueMessage) Priority() int { return 0 }
func (d *ClueMessage) Compact(expect float64) (chat.AgentMessage, float64) {
	copy := *d
	copy.duplicateOf = ""
	if d.Kind != unit.ClueDoc {
		return &copy, 1
	}
	rawTokens := llm.CountTokens(d.Raw().TextContent())
	currentTokens := llm.CountTokens(copy.TextContent())
	if float64(currentTokens) > float64(rawTokens)*expect {
		candidate := copy
		candidate.reference = true
		if next := llm.CountTokens(candidate.TextContent()); next < currentTokens {
			copy, currentTokens = candidate, next
		}
	}
	return &copy, float64(currentTokens) / float64(max(rawTokens, 1))
}
func (d *ClueMessage) ContextItems() []chat.ContextItem {
	representation := "full"
	if d.reference || d.duplicateOf != "" {
		representation = "reference"
	}
	return []chat.ContextItem{{ContextKey: chat.ContextKey{Kind: "clue", Identity: (ClueArtifact{ClueKind: d.Kind, Text: d.Text}).ID()}, Representation: representation, Ref: d.Ref, Reason: d.label}}
}

func clueCodecOptions() []codec.Option {
	return []codec.Option{codec.WithHandler[*ClueMessage, clueRecord]("ccr.clue.v1", clueCodec{}), codec.Type[ClueArtifact]("ccr.clue-artifact.v1"), codec.Type[reviewSection]("ccr.review-section.v1")}
}

type clueRecord struct {
	Kind        unit.ClueKind `codec:"kind"`
	Relation    unit.Relation `codec:"relation"`
	Text        string        `codec:"text"`
	Ref         string        `codec:"ref"`
	Snapshot    string        `codec:"snapshot"`
	Timestamp   time.Time     `codec:"timestamp"`
	Label       string        `codec:"label"`
	Reference   bool          `codec:"reference"`
	DuplicateOf string        `codec:"duplicate_of"`
}
type clueCodec struct{}

func (clueCodec) Encode(m *ClueMessage) (clueRecord, error) {
	return clueRecord{m.Kind, m.Relation, m.Text, m.Ref, m.Snapshot, m.timestamp, m.label, m.reference, m.duplicateOf}, nil
}
func (clueCodec) Decode(m clueRecord) (*ClueMessage, error) {
	return &ClueMessage{Clue: unit.Clue{Kind: m.Kind, Relation: m.Relation, Text: m.Text, Ref: m.Ref, Snapshot: m.Snapshot}, timestamp: m.Timestamp, label: m.Label, reference: m.Reference, duplicateOf: m.DuplicateOf}, nil
}
