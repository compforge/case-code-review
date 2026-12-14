package runner

import (
	"reflect"
	"strings"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
	"github.com/qiankunli/case-code-review/internal/transcript/codec"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/unit"
)

func TestClueMessageProjectionRetainsProvenanceAndRebuildsCoverage(t *testing.T) {
	text := strings.Repeat("The caller must preserve cancellation and return the original failure. ", 20)
	first := newDocClueMessage("caller.go::Run", "", "caller docstring", text)
	second := newDocClueMessage("other.go::Run", "", "used type docstring", text)
	before := newDocClueMessage("caller.go::Run", "base", "before change", text)
	changed := newDocClueMessage("caller.go::Run", "", "changed docstring", text+"Different guarantee.")
	input := []chat.AgentMessage{first, second, before, changed}
	withClueManager(t, input, func(manager chat.ArtifactManager) {
		if len(manager.ListArtifacts()) != 2 {
			t.Fatalf("document identity: %d", len(manager.ListArtifacts()))
		}
		project := func(messages []chat.AgentMessage) []chat.AgentMessage {
			return msg.TransformMaterials(chat.ProjectInput{Messages: messages, Artifacts: manager})
		}
		view := project(input)
		if strings.Contains(view[1].TextContent(), text) || !strings.Contains(view[1].TextContent(), "other.go::Run") || !strings.Contains(view[1].TextContent(), "used type docstring") {
			t.Fatal("dedup lost provenance or repeated the body")
		}
		if strings.Contains(view[2].TextContent(), text) || !strings.Contains(view[2].TextContent(), "before base") || !strings.Contains(view[3].TextContent(), "Different guarantee") {
			t.Fatal("conflated snapshots or changed documents")
		}
		again := project(view)
		for i := range view {
			if view[i].TextContent() != again[i].TextContent() {
				t.Fatal("projection is not idempotent")
			}
		}
		if view[1].Raw().TextContent() != second.TextContent() {
			t.Fatal("raw doc changed")
		}
		compacted, ratio := first.Compact(0)
		if ratio >= 1 {
			t.Fatal("document cannot be compacted independently")
		}
		restored := project([]chat.AgentMessage{compacted, view[1]})
		if !strings.Contains(restored[1].TextContent(), text) {
			t.Fatal("compaction left a dangling document reference")
		}
		removed := project(view[1:2])
		if !strings.Contains(removed[0].TextContent(), text) {
			t.Fatal("removing first occurrence left a dangling reference")
		}
		manager.DeleteArtifact(first.MaterialArtifact().ID())
		missing := project(input)
		if !strings.Contains(missing[1].TextContent(), text) {
			t.Fatal("unregistered document lost content")
		}
	})
}

func TestClueMessageCodecAndShortProjection(t *testing.T) {
	original := ClueArtifact{ClueKind: unit.ClueDoc, Text: "brief"}
	c, err := chat.NewCodec(codec.Type[ClueArtifact]("ccr.clue.v1"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := c.Marshal(chat.AgentState{Artifacts: []chat.Artifact{original}})
	if err != nil {
		t.Fatal(err)
	}
	var decoded chat.AgentState
	if err := c.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.Artifacts[0], original) || decoded.Artifacts[0].ID() != original.ID() {
		t.Fatal("codec changed document identity")
	}
	a, b := newDocClueMessage("a", "", "", "ok"), newDocClueMessage("b", "", "", "ok")
	view := msg.TransformMaterials(chat.ProjectInput{Messages: []chat.AgentMessage{a, b}})
	if len(view[1].TextContent()) > len(b.TextContent()) {
		t.Fatal("reference expanded a short document")
	}
}

func newDocClueMessage(ref, snapshot, label, text string) *ClueMessage {
	m := NewClueMessage(unit.Clue{Kind: unit.ClueDoc, Ref: ref, Snapshot: snapshot, Text: text})
	m.label = label
	return m
}

func withClueManager(t *testing.T, messages []chat.AgentMessage, check func(chat.ArtifactManager)) {
	t.Helper()
	manager := msg.NewMaterialSet(nil)
	manager.Observe(messages)
	check(manager)
}

func TestClueMessageRetainsKindAndDomainPolicy(t *testing.T) {
	body := strings.Repeat("Preserve this evidence and its constraints. ", 20)
	var input []chat.AgentMessage
	for _, kind := range []unit.ClueKind{unit.ClueDoc, unit.ClueSpec, unit.ClueRule, unit.ClueProject, unit.ClueLink} {
		clue := unit.Clue{Kind: kind, Relation: unit.RelCallee, Ref: "a.go::Run", Snapshot: "base", Text: body}
		message := NewClueMessage(clue)
		if message.Kind != kind || message.Clue != clue {
			t.Fatal("clue facts lost")
		}
		raw, ok := message.Raw().(*ClueMessage)
		if !ok || raw.Clue != clue {
			t.Fatal("raw lost clue type or facts")
		}
		compacted, _ := message.Compact(0)
		if kind != unit.ClueDoc && compacted.TextContent() != message.TextContent() {
			t.Fatal("doc compression applied to another clue kind")
		}
		input = append(input, message)
	}
	withClueManager(t, input, func(manager chat.ArtifactManager) {
		if len(manager.ListArtifacts()) != len(input) {
			t.Fatal("artifact identity conflated different clue kinds")
		}
		view := msg.TransformMaterials(chat.ProjectInput{Messages: input, Artifacts: manager})
		for _, m := range view {
			if !strings.Contains(m.TextContent(), body) {
				t.Fatal("different clue kinds were deduplicated")
			}
		}
	})
}
