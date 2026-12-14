package grouping

import (
	"context"
	"slices"
	"testing"

	"github.com/compforge/repokit/toolkit/go"
)

func functionFragments(t *testing.T, files map[string]string) []Fragment {
	t.Helper()
	var fs []Fragment
	for path, source := range files {
		if path == "go.mod" {
			continue
		}
		parts, err := repokit.SplitChange(context.Background(), added(path, source))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range parts {
			if !f.Counts().Only(repokit.ElementUnknown, repokit.ElementWhitespace) {
				fs = append(fs, f)
			}
		}
	}
	return fs
}
func unitForName(t *testing.T, r Result, name string) Unit {
	t.Helper()
	for _, f := range r.Fragments {
		for _, e := range f.After {
			if e.Name == name {
				for _, u := range r.Units {
					if slices.Contains(u.FragmentIDs, f.ID) {
						return u
					}
				}
			}
		}
	}
	t.Fatalf("missing %s in %+v", name, r)
	return Unit{}
}

func TestContainmentBeforeCallsUnderBudget(t *testing.T) {
	files := map[string]string{"go.mod": "module example\n", "a.go": "package p\ntype C struct{}\nfunc (c C) M(){ H() }\nfunc H(){}\n"}
	r, err := Group(context.Background(), functionFragments(t, files), nil, graph(t, "new", files), Options{MaxChangedLines: 2})
	if err != nil {
		t.Fatal(err)
	}
	c, m, h := unitForName(t, r, "C"), unitForName(t, r, "C.M"), unitForName(t, r, "H")
	if c.ID != m.ID || m.ID == h.ID {
		t.Fatalf("contains must win before calls: %+v edges=%+v", r.Units, r.Relations)
	}
	if len(r.Decisions) == 0 || r.Decisions[0].Strategy != "contains" {
		t.Fatal(r.Decisions)
	}
}

func TestCrossFileCallsExhaustRelationsBelowCountCeiling(t *testing.T) {
	files := map[string]string{"go.mod": "module example\n", "a.go": "package p\nfunc A(){B()}\n", "b.go": "package p\nfunc B(){}\n", "c.go": "package p\nfunc C(){D()}\n", "d.go": "package p\nfunc D(){}\n"}
	for _, ceiling := range []int{0, 2, 3, 4, 8} {
		r, err := Group(context.Background(), functionFragments(t, files), nil, graph(t, "new", files), Options{MaxUnits: ceiling})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Units) != 2 || r.LimitExceeded {
			t.Fatalf("ceiling=%d: %+v", ceiling, r)
		}
		if unitForName(t, r, "A").ID != unitForName(t, r, "B").ID || unitForName(t, r, "C").ID != unitForName(t, r, "D").ID {
			t.Fatalf("severed call pair: %+v", r)
		}
		if len(r.Decisions) != 2 {
			t.Fatal(r.Decisions)
		}
	}
}

func TestFileFallbackPrecedesNamespaceAndRetainsImport(t *testing.T) {
	files := map[string]string{"go.mod": "module example\n", "a.go": "package p\nimport _ \"external\"\nfunc A(){}\n", "b.go": "package p\nfunc B(){}\n"}
	r, err := Group(context.Background(), functionFragments(t, files), nil, graph(t, "new", files), Options{MaxUnits: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Units) != 2 || len(r.Merges) != 0 {
		t.Fatal(r)
	}
	if len(r.Decisions) != 1 || r.Decisions[0].Strategy != "file" {
		t.Fatal(r.Decisions)
	}
	a := unitForName(t, r, "A")
	if len(a.FragmentIDs) != 2 || len(a.Paths) != 1 {
		t.Fatal(a)
	}
}

func TestNamespaceLeavesBeforeModuleRoot(t *testing.T) {
	files := map[string]string{"go.mod": "module example\n", "p/a.go": "package p\nfunc A(){}\n", "p/b.go": "package p\nfunc B(){}\n", "q/c.go": "package q\nfunc C(){}\n"}
	r, err := Group(context.Background(), functionFragments(t, files), nil, graph(t, "new", files), Options{MaxUnits: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Units) != 2 || len(r.Merges) != 1 {
		t.Fatal(r)
	}
	if unitForName(t, r, "A").ID != unitForName(t, r, "B").ID || unitForName(t, r, "A").ID == unitForName(t, r, "C").ID {
		t.Fatal(r.Units)
	}
}

func TestCountTargetCannotOverrideBudget(t *testing.T) {
	files := map[string]string{"go.mod": "module example\n", "a.go": "package p\nfunc A(){}\nfunc B(){}\n"}
	r, err := Group(context.Background(), functionFragments(t, files), nil, graph(t, "new", files), Options{MaxUnits: 1, MaxDiffSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Units) != 2 || !r.LimitExceeded {
		t.Fatal(r)
	}
}

// +case:id=three_level_capacity,desc=`two changed callees compete for one free file slot`,expect=`prefer document support then directory support without admitting unrelated declarations`
// +link=component://docs/unit-model.md
func TestGraphLevelsRankCompetingCalls(t *testing.T) {
	for _, tc := range []struct{ name, extra, other, want string }{
		{"document", "func Other(){right.Extra()}", "left.Extra();left.More()", "Right"},
		{"directory", "", "left.Extra()", "Left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"go.mod":     "module example.org/demo\n",
				"entry.go":   "package demo\nimport \"example.org/demo/left\"\nimport \"example.org/demo/right\"\nfunc Entry(){left.Left();right.Right()}\n" + tc.extra + "\n",
				"other.go":   "package demo\nimport \"example.org/demo/left\"\nfunc Unchanged(){" + tc.other + "}\n",
				"left/a.go":  "package left\nfunc Left(){}\nfunc Extra(){}\nfunc More(){}\n",
				"right/b.go": "package right\nfunc Right(){}\nfunc Extra(){}\nfunc Independent(){}\n",
			}
			var changed []Fragment
			for _, f := range functionFragments(t, files) {
				for _, el := range f.After {
					switch el.Name {
					case "Entry", "Left", "Right", "Independent":
						changed = append(changed, f)
					}
				}
			}
			g := graph(t, "after", files)
			for range 2 {
				r, err := Group(t.Context(), changed, nil, g, Options{MaxFiles: 2})
				if err != nil {
					t.Fatal(err)
				}
				entry := unitForName(t, r, "Entry")
				if len(r.Units) != 3 || len(entry.Paths) != 2 || unitForName(t, r, tc.want).ID != entry.ID || unitForName(t, r, "Independent").ID == entry.ID {
					t.Fatalf("unexpected groups %v, relations=%+v", entry.Paths, r.Relations)
				}
				if len(entry.Relations) == 0 || len(entry.Boundaries) == 0 {
					t.Fatal("missing chosen or cut edge")
				}
				kept, cut := entry.Relations[0], entry.Boundaries[0]
				if tc.name == "document" && (kept.DocumentSupport <= cut.DocumentSupport || kept.DirectorySupport >= cut.DirectorySupport) ||
					tc.name == "directory" && (kept.DocumentSupport != cut.DocumentSupport || kept.DirectorySupport <= cut.DirectorySupport) {
					t.Fatalf("kept=%+v cut=%+v", kept, cut)
				}
				slices.Reverse(changed)
			}
		})
	}
}
