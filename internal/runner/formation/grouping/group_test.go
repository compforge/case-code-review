package grouping

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	cg "github.com/compforge/codegraph"
	"github.com/compforge/repokit/toolkit/go"
)

func graph(t *testing.T, id string, files map[string]string) *cg.Graph {
	t.Helper()
	var docs []cg.Document
	for p, s := range files {
		docs = append(docs, cg.Document{Path: p, Content: []byte(s)})
	}
	g, _, err := cg.Build(context.Background(), id, docs, cg.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return g
}
func added(path, source string) Change {
	lines := strings.Split(strings.TrimSuffix(source, "\n"), "\n")
	return Change{NewPath: path, IsNew: true, NewFileContent: source, Diff: fmt.Sprintf("@@ -0,0 +1,%d @@\n+%s\n", len(lines), strings.Join(lines, "\n+")), Insertions: int64(len(lines))}
}

func TestSharedImportDoesNotMergeUsers(t *testing.T) {
	for _, tc := range []struct{ path, source string }{
		{"app.go", "package p\nimport \"fmt\"\nfunc A(){fmt.Println(1)}\nfunc B(){fmt.Println(2)}\n"},
		{"app.py", "import json\ndef a():\n    return json.dumps(1)\ndef b():\n    return json.dumps(2)\n"},
		{"app.ts", "import {parse} from './lib';\nexport function a(){return parse('1')}\nexport function b(){return parse('2')}\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			g := graph(t, "after", map[string]string{tc.path: tc.source, "lib.ts": "export function parse(s:string){return s}"})
			result, err := Form(context.Background(), Input{Changes: []Change{added(tc.path, tc.source)}, After: g})
			if err != nil {
				t.Fatal(err)
			}
			var imports []string
			for _, f := range result.Fragments {
				if f.Counts().Only(repokit.ElementImport) {
					imports = append(imports, f.ID)
				}
			}
			if len(imports) != 1 {
				t.Fatalf("imports=%v", imports)
			}
			users := 0
			for _, u := range result.Units {
				if slices.Contains(u.FragmentIDs, imports[0]) {
					users++
				}
			}
			want := 2
			if tc.path == "app.go" {
				want = 1
			} // Current CodeGraph has no qualified Go import binding.
			if users != want {
				t.Fatalf("want two independent users of shared import, got %d; %+v edges=%+v", users, result.Units, result.Relations)
			}
			if err := repokit.ValidateFragmentEdits(added(tc.path, tc.source), result.Fragments); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUnboundAndUnattachedImportsCoalesceByKind(t *testing.T) {
	source := "package p\nimport (\n _ \"one\"\n _ \"two\"\n)\n\nfunc A(){}\n"
	r, err := Form(context.Background(), Input{Changes: []Change{added("a.go", source)}, After: graph(t, "new", map[string]string{"a.go": source})})
	if err != nil {
		t.Fatal(err)
	}
	imports, unknown := 0, 0
	for _, u := range r.Units {
		kinds := map[repokit.ElementKind]bool{}
		for _, id := range u.FragmentIDs {
			for _, f := range r.Fragments {
				if f.ID == id {
					for kind := range f.Counts().After {
						kinds[kind] = true
					}
				}
			}
		}
		if kinds["import"] {
			imports++
			if kinds["function"] || kinds["unknown"] {
				t.Fatal("unattached import guessed a user", u)
			}
		}
		if kinds["unknown"] {
			unknown++
		}
	}
	if imports != 1 || unknown != 1 {
		t.Fatalf("coalescing: %+v", r.Units)
	}
}

func TestCrossFileMergeDeduplicatesSharedFragmentAndHonorsBudget(t *testing.T) {
	files := map[string]string{"go.mod": "module example\n", "a.go": "package p\nimport \"fmt\"\nfunc A(){fmt.Println(1); C()}\nfunc B(){fmt.Println(2); C()}\n", "b.go": "package p\nfunc C(){}\n"}
	input := Input{Changes: []Change{added("a.go", files["a.go"]), added("b.go", files["b.go"])}, After: graph(t, "after", files)}
	r, err := Form(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	cross := 0
	for _, u := range r.Units {
		if len(u.Paths) > 1 {
			cross++
			seen := map[string]bool{}
			for _, id := range u.FragmentIDs {
				if seen[id] {
					t.Fatal("duplicate shared fragment", id)
				}
				seen[id] = true
			}
		}
	}
	if cross != 1 {
		t.Fatalf("cross groups %+v", r.Units)
	}
	input.Options.MaxDiffSize = 1
	r, err = Form(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range r.Units {
		if len(u.Paths) > 1 {
			t.Fatal("crossed budget", u)
		}
	}
	blocked := false
	for _, s := range r.Steps {
		blocked = blocked || s.BudgetBlocked > 0
	}
	if !blocked {
		t.Fatal("missing cut reason")
	}
	input.Options = Options{}
	slices.Reverse(input.Changes)
	again, err := Form(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(input.Changes)
	original, _ := Form(context.Background(), input)
	if !reflect.DeepEqual(again, original) {
		t.Fatal("input order changed formation")
	}
}

func TestOldSideRenameAndCancellation(t *testing.T) {
	old := "package p\nfunc A(){}\n"
	next := "package p\nfunc A(){println(1)}\n"
	ch := Change{OldPath: "old.go", NewPath: "new.go", OldContentKnown: true, OldFileContent: old, NewFileContent: next, BeforeRef: "old", AfterRef: "new", IsRenamed: true, Diff: "@@ -2 +2 @@\n-func A(){}\n+func A(){println(1)}\n", Insertions: 1, Deletions: 1}
	fs, err := repokit.SplitChange(context.Background(), ch)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 || fs[0].Before[0].Path != "old.go" || fs[0].After[0].Path != "new.go" || fs[0].BeforeRef == fs[0].AfterRef {
		t.Fatal(fs)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Form(ctx, Input{}); err == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestUnknownFragmentsCoalesceOnlyWithinFile(t *testing.T) {
	fs := []Fragment{
		{Path: "a.txt", Diff: "@@ -1 +1 @@\n-a\n+b\n"},
		{Path: "a.txt", Diff: "@@ -9 +9 @@\n-c\n+d\n"},
		{Path: "b.txt", Diff: "@@ -1 +1 @@\n-e\n+f\n"},
	}
	r, err := Group(context.Background(), fs, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Units) != 2 {
		t.Fatalf("unknown groups=%+v", r.Units)
	}
	for _, u := range r.Units {
		if len(u.Paths) != 1 {
			t.Fatal(u)
		}
		if u.Paths[0] == "a.txt" && len(u.FragmentIDs) != 2 {
			t.Fatal(u)
		}
	}
}

// +case=Sharing a directory cannot join independent modules to meet the unit count target.
// +link=component://docs/unit-model.md
func TestDirectoryDoesNotMergeIndependentUnits(t *testing.T) {
	files := map[string]string{"src/a.ts": "export function Alpha(){}\n", "src/b.ts": "export function Beta(){}\n"}
	result, err := Group(t.Context(), functionFragments(t, files), nil, graph(t, "after", files), Options{MaxUnits: 1})
	if err != nil || len(result.Units) != 2 || !result.LimitExceeded {
		t.Fatalf("directory merged independent modules: %+v, %v", result, err)
	}
}

// +case=An exhausted graph query cannot hide edits or publish partial merge evidence.
// +link=component://docs/unit-model.md
func TestDependencyQueryBudgetKeepsEveryEdit(t *testing.T) {
	files := map[string]string{"a.go": "package p\nfunc A(){B();B()}\n", "b.go": "package p\nfunc B(){}\n"}
	docs := []cg.Document{{Path: "a.go", Content: []byte(files["a.go"])}, {Path: "b.go", Content: []byte(files["b.go"])}}
	g, _, err := cg.Build(t.Context(), "after", docs, cg.Options{MaxResultRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	fs := functionFragments(t, files)
	for _, fileOnly := range []bool{false, true} {
		r, err := Group(t.Context(), fs, nil, g, Options{FileOnly: fileOnly, MaxUnits: 2})
		if err != nil {
			t.Fatal(err)
		}
		gap := slices.ContainsFunc(r.Diagnostics, func(d Diagnostic) bool { return d.Code == "grouping_query_budget" })
		if gap == fileOnly || len(r.Relations) != 0 || len(r.Units) != 2 || unitForName(t, r, "A").ID == unitForName(t, r, "B").ID {
			t.Fatalf("fileOnly=%t units=%v diagnostics=%v", fileOnly, r.Units, r.Diagnostics)
		}
	}
}
