package grouping

import (
	"reflect"
	"slices"
	"testing"

	cg "github.com/compforge/codegraph"
)

// +case=Directory fallback joins the closest siblings first, respects known roots and leaves unowned targets outside.
func TestDirectoryContraction(t *testing.T) {
	files := map[string]string{
		"one/api/read/a.go":  "package p\nfunc A(){}\n",
		"one/api/write/b.go": "package p\nfunc B(){}\n",
		"one/db/c.go":        "package p\nfunc C(){}\n",
		"two/api/read/d.go":  "package p\nfunc D(){}\n",
		"else/e.go":          "package p\nfunc E(){}\n",
	}
	roots := map[string]string{"one/api/read/a.go": "one", "one/api/write/b.go": "one", "one/db/c.go": "one", "two/api/read/d.go": "two"}
	fs := functionFragments(t, files)
	for _, limit := range []int{5, 4, 3, 1} {
		opts := Options{ComponentRoots: roots, MaxUnits: limit}
		r, err := Group(t.Context(), fs, nil, nil, opts)
		if err != nil || len(r.Units) != max(3, limit) || r.LimitExceeded != (limit < 3) {
			t.Fatal(err, r.Steps)
		}
		a := unitForName(t, r, "A")
		if (a.ID == unitForName(t, r, "B").ID) != (limit <= 4) || (a.ID == unitForName(t, r, "C").ID) != (limit <= 3) || len(a.Relations) > 0 {
			t.Fatal(a)
		}
		slices.Reverse(fs)
		again, err := Group(t.Context(), fs, nil, nil, opts)
		if err != nil || !reflect.DeepEqual(again, r) {
			t.Fatalf("unstable partition at %d: %v", limit, err)
		}
	}
	r, err := Group(t.Context(), fs, nil, nil, Options{ComponentRoots: roots, MaxUnits: 1, MaxChangedLines: 1})
	if err != nil || len(r.Units) != 5 || !r.LimitExceeded {
		t.Fatal(err, r.Steps)
	}
}

func TestAggregateCommunitiesDoNotInventSymbolEvidence(t *testing.T) {
	files := map[string]string{
		"go.mod":       "module example\n",
		"entry.go":     "package demo\nimport \"example/sub\"\nfunc A(){}\nfunc Other(){sub.Save()}\n",
		"sub/data.go":  "package sub\nfunc B(){}\nfunc Save(){}\n",
		"sub/extra.go": "package sub\nfunc C(){}\n",
	}
	g := graph(t, "after", files)
	for _, tc := range []struct{ symbol, level string }{{"B", "document"}, {"C", "directory"}} {
		var fs []Fragment
		for _, f := range functionFragments(t, files) {
			for _, e := range f.After {
				if e.Name == "A" || e.Name == tc.symbol {
					fs = append(fs, f)
				}
			}
		}
		r, err := Group(t.Context(), fs, nil, g, Options{MaxUnits: 1})
		if err != nil || len(r.Units) != 1 || len(r.Relations) != 0 || r.Steps[len(r.Steps)-1].Strategy != tc.level {
			t.Fatalf("%s %v %+v", tc.level, err, r.Steps)
		}
	}
}

// +case=An edited caller or subtype follows its edited dependency across directories before packing its unrelated neighbour.
// +link=component://docs/unit-model.md
func TestDirectEvidenceBeforeDirectory(t *testing.T) {
	for _, tc := range []struct {
		kind cg.RelationKind
		a, b string
	}{
		{cg.Calls, "func A(){lib.B()}", "func B(){}"},
		{cg.Extends, "type A interface{lib.B}", "type B interface{Run()}"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			files := map[string]string{"go.mod": "module example.org/demo\n", "api/a.go": "package api\nimport \"example.org/demo/lib\"\n" + tc.a + "\n", "api/c.go": "package api\nfunc C(){}\n", "lib/b.go": "package lib\n" + tc.b + "\n"}
			var fs []Fragment
			for _, f := range functionFragments(t, files) {
				for _, e := range f.After {
					if e.Name == "A" || e.Name == "B" || e.Name == "C" {
						fs = append(fs, f)
						break
					}
				}
			}
			g := graph(t, "after", files)
			roots := map[string]string{"api/a.go": ".", "api/c.go": ".", "lib/b.go": "."}
			for _, limit := range []int{3, 2, 1} {
				r, err := Group(t.Context(), fs, nil, g, Options{MaxUnits: limit, MaxFiles: 2, ComponentRoots: roots})
				if err != nil {
					t.Fatal(err)
				}
				a := unitForName(t, r, "A")
				if len(r.Units) != 2 || a.ID != unitForName(t, r, "B").ID || a.ID == unitForName(t, r, "C").ID || !slices.ContainsFunc(a.Relations, func(e Relation) bool { return e.Link.Kind == tc.kind }) || r.LimitExceeded != (limit == 1) {
					t.Fatalf("limit %d, units %d, steps %+v, edges %+v", limit, len(r.Units), r.Steps, r.Relations)
				}
			}
		})
	}
}

func TestCallAndHierarchyCompeteWithReference(t *testing.T) {
	for _, kind := range []cg.RelationKind{cg.Calls, cg.Extends, cg.Implements, cg.Overrides} {
		edges := []Relation{{FromFragment: "entry", ToFragment: "field"}, {FromFragment: "entry", ToFragment: "target"}}
		edges[0].Link.Kind = cg.Reads
		edges[0].DocumentSupport = 10
		edges[1].Link.Kind = kind
		orderRelations(edges, map[string]Fragment{})
		if edges[0].Link.Kind != kind {
			t.Fatalf("%s lost to aggregate support", kind)
		}
	}
}
