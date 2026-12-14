package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/language"
	"github.com/qiankunli/case-code-review/internal/runner/feature"
	"github.com/qiankunli/case-code-review/internal/unit"
	"github.com/qiankunli/case-code-review/internal/unit/sourcecontext"
)

func newPreloadRunner(t *testing.T, files map[string]string) *Runner {
	t.Helper()
	dir := t.TempDir()
	for path, content := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg := tool.NewRegistry()
	reg.Register(tool.NewFileRead(&tool.FileReader{RepoDir: dir, Mode: tool.ModeWorkspace}))
	return &Runner{args: Args{RepoDir: dir, Tools: reg}}
}

func TestPreloadReviewFilesWholeSource(t *testing.T) {
	a := newPreloadRunner(t, map[string]string{
		"pkg/a.go": "package a\n\nfunc F() {}\n",
	})
	u := unit.UnitOf(unit.Fragment{Path: "pkg/a.go", Symbols: []string{"pkg/a.go::F"}})
	own, outcomes := a.preloadReviewFiles(context.Background(), u)
	if len(own) != 1 {
		t.Fatalf("preloaded files off: own=%d", len(own))
	}
	if own[0].Path != "pkg/a.go" || own[0].Label != "code under review" ||
		!strings.Contains(own[0].Content, "1|package a") || !strings.Contains(own[0].Content, "3|func F() {}") {
		t.Fatalf("own source off: %+v", own[0])
	}
	if own[0].Priority() != priorityUnitSource {
		t.Fatalf("diff file priority = %d, want %d", own[0].Priority(), priorityUnitSource)
	}
	if !strings.Contains(own[0].Outline, "File outline: pkg/a.go (go)") ||
		!strings.Contains(own[0].Outline, "func F()") {
		t.Fatalf("own outline off:\n%s", own[0].Outline)
	}
	if len(outcomes) != 1 || outcomes[0] != "whole pkg/a.go" {
		t.Fatalf("outcomes = %v", outcomes)
	}

	missing := unit.UnitOf(unit.Fragment{Path: "gone.go"})
	own, outcomes = a.preloadReviewFiles(context.Background(), missing)
	if len(own) != 0 || len(outcomes) != 1 || outcomes[0] != "unreadable gone.go" {
		t.Fatalf("missing source result off: own=%d outcomes=%v", len(own), outcomes)
	}
}

func TestPreloadReviewFilesKeepsLargeWholeSource(t *testing.T) {
	big := strings.Repeat("x", 40*1024)
	a := newPreloadRunner(t, map[string]string{"big.go": big, "small.go": "ok\n"})
	u := unit.Unit{
		Scope: unit.ScopeCallChain,
		Fragments: []unit.Fragment{
			{Path: "big.go"},
			{Path: "small.go"},
		},
	}
	own, outcomes := a.preloadReviewFiles(context.Background(), u)
	if len(own) != 2 || own[0].Path != "big.go" || own[1].Path != "small.go" ||
		!strings.Contains(own[0].Content, big) {
		t.Fatalf("full source preload off: own=%+v", own)
	}
	if len(outcomes) != 2 || outcomes[0] != "whole big.go" || outcomes[1] != "whole small.go" {
		t.Fatalf("outcomes = %v", outcomes)
	}
}

func TestPreloadReviewFilesAddsBoundedCallNeighbors(t *testing.T) {
	a := newPreloadRunner(t, map[string]string{
		"a.go": "package p\n\nfunc F() {}\n",
		"b.go": "package p\n\nfunc G() {}\n",
		"c.go": "package p\n\nfunc Entry() {\n\tF()\n}\n",
	})
	u := unit.NewRelatedUnit([]unit.Fragment{
		{Path: "a.go", Symbols: []string{"a.go::F"}},
		{Path: "b.go", Symbols: []string{"b.go::G"}},
	})
	u.Clues = []unit.Clue{
		{Kind: unit.ClueSpec, Relation: unit.RelCaller, Ref: "c.go::Entry", Text: "spec"},
		{Kind: unit.ClueDoc, Relation: unit.RelCallee, Ref: "a.go::F2", Text: "member file — skip"},
		{Kind: unit.ClueSpec, Relation: unit.RelOwner, Ref: "d.go::T", Text: "not a call edge — skip"},
	}
	own, _ := a.preloadReviewFiles(t.Context(), u)
	entries, _ := a.initialFileContext(t.Context(), u, nil, own)
	if len(own) != 2 || len(entries) != 2 || entries[0].Path != "c.go" || entries[0].View != msg.ViewOutline || !strings.Contains(entries[0].Content, "func Entry") || strings.Contains(entries[0].Content, "F()") {
		t.Fatalf("unexpected navigation: %+v", entries)
	}
	a.features = feature.Set{feature.NeighborSource: false}
	entries, _ = a.initialFileContext(t.Context(), u, nil, own)
	if len(entries) != 1 || entries[0].Path != "d.go" {
		t.Fatalf("neighbor_source off: %+v", entries)
	}
}

func TestAssembleReviewMessages(t *testing.T) {
	build := func(unitSlot, relatedSlot string) []chat.Message {
		return []chat.Message{
			chat.SystemMsg("sys"),
			chat.UserMsg("task\n[unit:" + unitSlot + "]\n[rel:" + relatedSlot + "]"),
		}
	}
	own := []*msg.File{
		msg.NewFile("a.go", 1, 2, 2, "File: a.go (Total lines: 2)\n1|x\n2|y").ConfigurePresentation("code under review", ""),
	}
	initial := []msg.FileContextEntry{{Path: "n.go", View: msg.ViewReference}}
	a := &Runner{}

	domain := a.assembleReviewMessages(build, own, initial)
	if len(domain) != 4 {
		t.Fatalf("messages = %d, want 4", len(domain))
	}
	taskWire, _ := domain[1].ToMessage()
	taskText := taskWire.TextContent()
	if !strings.Contains(taskText, unitSourcePointer) || !strings.Contains(taskText, relatedSourcePointer) {
		t.Fatalf("task slots off:\n%s", taskText)
	}
	if _, ok := domain[0].(chat.Message); !ok {
		t.Fatalf("system task should use the generic message type: %T", domain[0])
	}
	if domain[3] != own[0] {
		t.Fatal("assembly must pass full File messages to Harness unchanged")
	}
}

func TestInitialFileContextUsesOutlineAndRepositoryReferences(t *testing.T) {
	a := newPreloadRunner(t, map[string]string{
		"a.go":           "package p\n\nfunc F() {}\n",
		"owner.go":       "package p\n\ntype Owner struct{}\n",
		"repository.go":  "package p\n\nfunc RepositoryUser() { F() }\n",
		"pyproject.toml": "[project]\nname = 'p'\n",
	})
	a.repoIndex = sourcecontext.Scan(language.NewAnalyzer(a.args.RepoDir))
	u := unit.UnitOf(unit.Fragment{Path: "a.go", Symbols: []string{"a.go::F"}})
	u.Clues = []unit.Clue{
		{Relation: unit.RelOwner, Ref: "owner.go::Owner"},
		{Relation: unit.RelProject, Ref: "pyproject.toml"},
	}
	own, _ := a.preloadReviewFiles(context.Background(), u)
	entries, attempts := a.initialFileContext(context.Background(), u, nil, own)
	byPath := make(map[string]msg.FileContextEntry)
	for _, entry := range entries {
		byPath[entry.Path] = entry
	}
	if byPath["owner.go"].View != msg.ViewOutline || !strings.Contains(byPath["owner.go"].Content, "type Owner") {
		t.Fatalf("owner context = %+v", byPath["owner.go"])
	}
	if byPath["pyproject.toml"].View != msg.ViewReference {
		t.Fatalf("project context = %+v", byPath["pyproject.toml"])
	}
	if byPath["owner.go"].Reason != "owner" || byPath["owner.go"].Ref != "owner.go::Owner" {
		t.Fatalf("owner admission = %+v", byPath["owner.go"])
	}
	if byPath["repository.go"].Reason != "repository_reference" {
		t.Fatalf("repository context = %+v", byPath["repository.go"])
	}
	if len(attempts) != 2 || attempts[0].Path != "owner.go" || attempts[0].Outcome != "admitted" ||
		attempts[1].Path != "repository.go" || attempts[1].Outcome != "admitted" {
		t.Fatalf("initial outline attempts = %+v", attempts)
	}
}

// +case=Overlapping current owners merge. A separate edit keeps its own coordinates, and old owners cannot expose unrelated current bodies.
// +link=component://docs/unit-model.md
func TestUnitSourceRanges(t *testing.T) {
	a := newPreloadRunner(t, map[string]string{"new.go": "package p\n" + strings.Repeat("// body\n", 60) + "// unrelated\n", "gone.go": "wrong snapshot"})
	anchor := func(start, end int) language.Anchor {
		return language.Anchor{Path: "new.go", Span: language.Span{Start: start, End: end}}
	}
	u := unit.Unit{Fragments: []unit.Fragment{
		{Path: "new.go", OldPath: "old.go", After: []language.Anchor{anchor(17, 19), anchor(12, 17)}, Before: []language.Anchor{anchor(53, 62)}},
		{Path: "new.go", After: []language.Anchor{anchor(11, 13)}, Diff: "@@ -29,0 +30,1 @@\n+// body\n"},
		{Path: "gone.go", Status: "deleted", Deletions: 2},
		{Path: "other.go", Before: []language.Anchor{anchor(1, 3)}, Deletions: 1},
	}}
	files, outcomes := a.preloadReviewFiles(t.Context(), u)
	if len(files) != 2 || files[0].Start != 11 || files[0].End != 19 || files[1].Start != 30 || files[1].End != 30 ||
		strings.Join(outcomes, ",") != "ranged new.go:11-19,ranged new.go:30-30,diff only gone.go,diff only other.go" {
		t.Fatalf("ranges=%v", outcomes)
	}
	a.features = feature.Set{feature.RangedPreload: false}
	files, _ = a.preloadReviewFiles(t.Context(), u)
	if len(files) != 1 || !strings.Contains(files[0].Content, "62|// unrelated") {
		t.Fatal("whole file fallback missing")
	}
	a.features = nil
	u.Fragments[0].After = []language.Anchor{anchor(17, 100)}
	files, _ = a.preloadReviewFiles(t.Context(), u)
	if len(files) != 1 || files[0].Start != 1 || files[0].End != 62 {
		t.Fatal("invalid current owner truncated target")
	}
}
