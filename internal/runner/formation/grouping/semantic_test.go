package grouping

import (
	"context"
	"testing"

	cg "github.com/compforge/codegraph/pkg"
)

// +case:id=semantic_unit_evidence,expect=`Changed occurrences retain their operation as touched declaration dependencies, never BindsTo or occurrence endpoints`
func TestSemanticUnitEvidence(t *testing.T) {
	files := map[string]string{"app.go": "package app\nvar count int\ntype Model struct{}\nfunc handler(){}\nfunc register(f func()){}\nfunc entry(m Model){handler(); register(handler); count += 1; _ = count}\n"}
	g := graph(t, "new", files)
	result, err := Group(context.Background(), functionFragments(t, files), nil, g, Options{})
	if err != nil {
		t.Fatal(err)
	}
	touched := map[cg.RelationKind]bool{}
	for _, e := range result.Relations {
		source, _ := g.Node(e.Link.Source)
		target, _ := g.Node(e.Link.Target)
		if e.Link.Kind == cg.BindsTo || source.Kind.IsOccurrence() || target.Kind.IsOccurrence() {
			t.Fatalf("navigation leaked into Unit dependency: %+v", e)
		}
		if e.Link.Touched {
			touched[e.Link.Kind] = true
		}
	}
	for _, kind := range []cg.RelationKind{cg.Calls, cg.Reads, cg.Writes, cg.UsesType} {
		if !touched[kind] {
			t.Errorf("missing touched %s: %+v", kind, result.Relations)
		}
	}
}

// +case=Only a type-constrained method call connects changed fragments. A same-name candidate on an unknown receiver stays out of the review graph.
func TestMethodCallEvidenceForGrouping(t *testing.T) {
	files := map[string]string{"app.ts": `class Store {
  save() {}
}
function typed(s: Store) { s.save() }
function dynamic(s: unknown) { s.save() }
`}
	g := graph(t, "new", files)
	var candidate bool
	for _, edge := range g.Relations() {
		if edge.Kind == cg.Calls && edge.Confidence == cg.Speculative {
			candidate = true
		}
	}
	if !candidate {
		t.Fatal("fixture needs a speculative method candidate")
	}
	result, err := Group(t.Context(), functionFragments(t, files), nil, g, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var touched bool
	for _, e := range result.Relations {
		if e.Link.Kind != cg.Calls {
			continue
		}
		if e.SourceName != "typed" || e.TargetName != "Store.save" || e.Link.Confidence != cg.Constrained {
			t.Fatalf("unexpected call in grouping: %+v", e)
		}
		touched = touched || e.Link.Touched
	}
	if !touched {
		t.Fatalf("missing typed call at edited site: %+v", result.Relations)
	}
}
