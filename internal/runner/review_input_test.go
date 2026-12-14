package runner

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/config/rules"
	"github.com/qiankunli/case-code-review/internal/config/template"
	"github.com/qiankunli/case-code-review/internal/harness"
	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/runner/prcomment"
	"github.com/qiankunli/case-code-review/internal/runner/unitreview"
	"github.com/qiankunli/case-code-review/internal/unit"
)

func TestCapturedPR139CluesReduceActualProjection(t *testing.T) {
	data, err := os.ReadFile("testdata/pr139-clues.json")
	if err != nil {
		t.Fatal(err)
	}
	var clues []unit.Clue
	if err := json.Unmarshal(data, &clues); err != nil {
		t.Fatal(err)
	}
	if len(clues) != 22 {
		t.Fatal(len(clues))
	}
	_, documents := separateClueDocuments(clues)
	view := harness.ProjectContext(documents, msg.Artifacts(documents), true)
	var content strings.Builder
	for _, message := range view {
		content.WriteString(message.TextContent())
		content.WriteByte('\n')
	}
	original, _, _ := renderClues(clues)
	oldTokens, newTokens := llm.CountTokens(original), llm.CountTokens(content.String())
	if newTokens >= oldTokens {
		t.Fatalf("real doc distribution expanded: before=%d after=%d", oldTokens, newTokens)
	}
	for _, clue := range clues {
		if !strings.Contains(content.String(), clue.Ref) || (clue.Snapshot != "" && !strings.Contains(content.String(), clue.Snapshot)) {
			t.Fatal("lost provenance", clue.Ref)
		}
	}
	t.Logf("PR139 22 docs: before=%d after=%d estimated tokens", oldTokens, newTokens)
}

func TestDryRunUsesExecutionInputAndProjection(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	runSelectionGit(t, repo, "init", "-q")
	runSelectionGit(t, repo, "config", "user.name", "Test")
	runSelectionGit(t, repo, "config", "user.email", "test@example.com")
	writeSelectionContent(t, repo, "go.mod", "module example.com/review\n\ngo 1.26\n")
	writeSelectionContent(t, repo, "a.go", "package p\n// Value returns the configured value.\nfunc Value() int { return 1 }\n")
	runSelectionGit(t, repo, "add", ".")
	runSelectionGit(t, repo, "commit", "-qm", "base")
	writeSelectionContent(t, repo, "a.go", "package p\n// Value returns the configured value.\nfunc Value() int { return 2 }\n")
	tmpl, err := template.LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	comments, err := prcomment.Load("prcomment/testdata/comments.json")
	if err != nil {
		t.Fatal(err)
	}
	a := New(Args{RepoDir: repo, Template: *tmpl, PRComments: comments})
	_, preview, _, err := a.DryRun(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(preview) != 1 {
		t.Fatal(len(preview))
	}
	units, err := a.splitUnits(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	input := a.prepareReviewInput(t.Context(), units[0])
	messages := a.reviewMessages(units[0], input, "")
	unitreview.AttachMessages(&units[0], messages)
	if len(units[0].Review().RelatedDiffs) != 0 {
		t.Fatal("primary diff duplicated in Unit evidence")
	}
	projected := harness.ProjectContext(messages, msg.Artifacts(messages), true)
	expected := chat.ToMessages(projected)
	if len(expected) != len(preview[0].ProjectedMessages) {
		t.Fatal("preview diverged")
	}
	for i, m := range expected {
		if m.TextContent() != preview[0].ProjectedMessages[i].TextContent() {
			t.Fatalf("message %d differs", i)
		}
	}
	// PR comments remain complete even though only a.go is changed and the
	// comment snapshot includes unanchored discussion and an other.go anchor.
	var prompt strings.Builder
	for _, m := range expected {
		prompt.WriteString(m.TextContent())
	}
	if strings.Count(prompt.String(), comments.Render()) != 1 {
		t.Fatal("R1 projection lost or duplicated the PR comment snapshot")
	}
	foundDiff := false
	for _, m := range messages {
		if _, ok := m.(*msg.Diff); ok {
			foundDiff = true
		}
		if _, ok := m.(msg.Instruction); ok && strings.Contains(m.TextContent(), "+func Value") {
			t.Fatal("diff still pinned inside task text")
		}
	}
	if !foundDiff || len(preview[0].Artifacts) == 0 || preview[0].EstimatedMessageTokens == 0 {
		t.Fatal("missing prepared materials")
	}
}

// +case=Plan and R1 share all targets, path-specific checklists and bounded links. Evidence paths never acquire target rules.
// +link=component://docs/review-pipeline.md
func TestUnitPlanAndReviewShareTargetsAndRules(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	history := recording.New(repo, "main", "test", recording.SessionOptions{})
	defer history.Finalize()
	tmpl, err := template.LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	var plan string
	client := timedReviewClient(func(_ context.Context, req chat.LLMRequest) (*chat.LLMResponse, error) {
		plan = req.Messages[1].TextContent()
		return reviewText("verify {{unit_paths}} literally"), nil
	})
	a := New(Args{RepoDir: repo, Session: history, Template: *tmpl, ChatModel: client, SystemRule: &rules.SystemRule{
		PathRules: []rules.PathRule{{Pattern: "*.go", Rule: "verify locks"}, {Pattern: "*.ts", Rule: "verify wire type"}, {Pattern: "*.py", Rule: "not a target"}},
	}})
	u := unit.Unit{ID: "cross-file", Fragments: []unit.Fragment{
		{Path: "a.go"}, {Path: "b.ts"}, {Path: "c.go"}, {Path: "b.ts"},
	}, Clues: []unit.Clue{
		{Kind: unit.ClueDependency, Relation: unit.RelSelf, Text: "a.go::Start -> c.go::Save"},
		{Kind: unit.ClueDependency, Relation: unit.RelUsed, Text: "a.go::Start -> other.py"},
		{Kind: unit.ClueRule, Relation: unit.RelSelf, Text: "preserve the key"},
	}}
	input := a.prepareReviewInput(t.Context(), u)
	planResult, err := a.executePlanPhase(t.Context(), recording.Scope{ID: u.ID, Kind: "unit", Paths: u.Paths()}, u.Diff(), input)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, m := range a.reviewMessages(u, input, planResult) {
		parts = append(parts, m.TextContent())
	}
	main := strings.Join(parts, "\n")
	for _, prompt := range []string{plan, main} {
		for _, want := range []string{"<unit_paths>\na.go\nb.ts\nc.go\n</unit_paths>", "a.go, c.go\nverify locks", "b.ts\nverify wire type", "preserve the key", "Within this Unit\na.go::Start -> c.go::Save", "Across the Unit boundary (context only)\na.go::Start -> other.py"} {
			if strings.Count(prompt, want) != 1 {
				t.Fatalf("expected one %q in %s", want, prompt)
			}
		}
		if strings.Contains(prompt, "not a target") || strings.Count(prompt, "verify locks") != 1 {
			t.Fatal(prompt)
		}
	}
	if planResult == "" || !strings.Contains(main, planResult) {
		t.Fatal("reinterpreted plan text as a placeholder")
	}
	if got := a.unitRules([]string{"a.go", "c.go"}); got != "verify locks" {
		t.Fatal(got)
	}
	if got := a.unitRules([]string{"a.go", "b.txt"}); got != "Apply only to a.go\nverify locks" {
		t.Fatal(got)
	}
	if got := a.unitFields(input, "").Replace("{{current_file_path}}"); got != "a.go\nb.ts\nc.go" {
		t.Fatal(got)
	}
}

// +case=The Unit task remains small, rules and specs survive pressure, and a compacted map can be restored after journal replay.
func TestUnitMaterialProjection(t *testing.T) {
	tmpl, err := template.LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	a := New(Args{RepoDir: t.TempDir(), Template: *tmpl})
	a.repoMap = strings.Repeat("pkg/a.go::Run\n", 100)
	input := reviewInput{targets: "a.go", rules: "keep rule {{repo_map}}", specCases: "keep contract", dependencies: "within unit", usageSites: "caller.go:10"}
	u := unit.UnitOf(unit.Fragment{Path: "a.go", Diff: "+line"})
	messages := a.reviewMessages(u, input, "")
	if strings.Contains(messages[1].TextContent(), "keep rule") || strings.Contains(messages[1].TextContent(), "caller.go:10") {
		t.Fatal("evidence pinned in task")
	}
	kinds := map[string]int{}
	for i, m := range messages {
		s, ok := m.(reviewSection)
		if !ok {
			continue
		}
		kinds[s.Kind]++
		reduced, _ := s.Compact(0)
		if s.Kind == "repo_map" {
			if reduced.TextContent() == s.TextContent() || reduced.Raw().TextContent() != s.TextContent() {
				t.Fatal("map lost raw evidence")
			}
			messages[i] = reduced
		}
		if (s.Kind == "spec" || s.Kind == "rule") && (!s.RequiredMaterial() || reduced.TextContent() != s.TextContent()) {
			t.Fatal("lost protected evidence")
		}
	}
	for _, kind := range []string{"rule", "spec", "repo_map", "usage_sites", "unit_dependencies"} {
		if kinds[kind] != 1 {
			t.Fatalf("sections: %v", kinds)
		}
	}
	c, err := msg.Codec(clueCodecOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	data, err := c.Marshal(chat.AgentState{Messages: messages})
	if err != nil {
		t.Fatal(err)
	}
	var state chat.AgentState
	if err := c.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	for i, m := range state.Messages {
		if m.TextContent() != messages[i].TextContent() || m.Raw().TextContent() != messages[i].Raw().TextContent() {
			t.Fatalf("message %d changed after replay", i)
		}
	}
	a.args.Template.MainTask.Messages[1].Content = "{{current_file_path}} {{system_rule}}"
	legacy := a.reviewMessages(u, input, "")
	if len(legacy) != 3 || legacy[1].TextContent() != "a.go keep rule {{repo_map}}" {
		t.Fatalf("custom template: %v", legacy)
	}
}
