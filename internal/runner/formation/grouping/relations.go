package grouping

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"

	cg "github.com/compforge/codegraph"
	"github.com/qiankunli/case-code-review/internal/language"
)

// relations keeps binding nodes as well as resolved declarations. This is why
// an import can travel with its users without guessing from identifier spelling.
func relations(ctx context.Context, fs []Fragment, graphs [2]localGraph) ([]Relation, error) {
	var out []Relation
	seen := map[Relation]bool{}
	for side, local := range graphs {
		g, owners := local.source, local.owners
		if len(owners) < 2 {
			continue
		}
		evidence, aliases, err := queryEvidence(ctx, g, owners)
		if err != nil {
			return nil, fmt.Errorf("group fragments in snapshot %s: %w", g.Snapshot(), err)
		}
		emit := func(source, target string, kind cg.RelationKind, confidence cg.Confidence, touched bool) {
			s, _ := g.Node(source)
			t, _ := g.Node(target)
			for _, i := range owners[source] {
				for _, j := range owners[target] {
					if i == j {
						continue
					}
					c := language.Connection{Snapshot: g.Snapshot(), Source: source, Target: target, Kind: kind, Confidence: confidence, Touched: touched}
					if s.Location != nil {
						c.SourcePath = s.Location.Path
					}
					if t.Location != nil {
						c.TargetPath = t.Location.Path
					}
					e := Relation{SourceName: s.QualifiedName, TargetName: t.QualifiedName, Before: side == 0, FromFragment: fs[i].ID, ToFragment: fs[j].ID, Link: c}
					if !seen[e] {
						seen[e] = true
						out = append(out, e)
					}
				}
			}
		}
		for _, e := range evidence {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			touched := false
			if e.site != nil {
				loc := locationSpan(*e.site)
				for _, i := range owners[e.source] {
					for _, span := range fs[i].ChangedSpans(side == 0) {
						if loc.Start <= span.End && loc.End >= span.Start {
							touched = true
						}
					}
				}
			}
			type hop struct {
				id         string
				confidence cg.Confidence
			}
			queue := []hop{{e.target, e.confidence}}
			visited := map[string]bool{}
			for len(queue) > 0 {
				h := queue[0]
				queue = queue[1:]
				if visited[h.id] {
					continue
				}
				visited[h.id] = true
				emit(e.source, h.id, e.kind, h.confidence, touched)
				for _, alias := range aliases[h.id] {
					queue = append(queue, hop{alias.Target, h.confidence.Weaker(alias.Confidence)})
				}
			}
		}
	}
	return out, nil
}

// CCR assigns review priorities. CodeGraph applies the same evidence
// discount to each candidate both during discovery and during packing.
func communityLink(e Relation) cg.CommunityLink {
	link := cg.CommunityLink{Source: e.FromFragment, Target: e.ToFragment, Confidence: e.Link.Confidence}
	switch e.Link.Kind {
	case cg.Contains, cg.Encloses:
		link.Weight = 5
	case cg.Implements, cg.Overrides:
		link.Weight = 4
	case cg.Calls, cg.Extends:
		link.Weight = 3
	case cg.Reads, cg.Writes:
		link.Weight = 2
	default:
		link.Weight = 1
	}
	return link
}

func orderRelations(out []Relation, byID map[string]Fragment) {
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if x, y := relationStrength(a, byID), relationStrength(b, byID); x != y {
			return x < y
		}
		if x, y := communityLink(a).EffectiveWeight(), communityLink(b).EffectiveWeight(); x != y {
			return x > y
		}
		if a.Link.Touched != b.Link.Touched {
			return a.Link.Touched
		}
		if a.Link.Confidence != b.Link.Confidence {
			return a.Link.Confidence.AtLeast(b.Link.Confidence)
		}
		if a.DocumentSupport != b.DocumentSupport {
			return a.DocumentSupport > b.DocumentSupport
		}
		if a.DirectorySupport != b.DirectorySupport {
			return a.DirectorySupport > b.DirectorySupport
		}
		if a.FromFragment != b.FromFragment {
			return a.FromFragment < b.FromFragment
		}
		if a.ToFragment != b.ToFragment {
			return a.ToFragment < b.ToFragment
		}
		if a.Before != b.Before {
			return a.Before
		}
		return a.Link.Kind < b.Link.Kind
	})
}

type snapshotError struct{ anchor, graph string }

func (e *snapshotError) Error() string {
	return "fragment snapshot " + e.anchor + " does not match graph " + e.graph
}

type dependency struct {
	source, target string
	kind           cg.RelationKind
	confidence     cg.Confidence
	site           *cg.Location
}

// Fragment grouping admits the same evidence tiers for symbol and aggregate edges.
func evidenceParams(ids []string) map[string]any {
	return map[string]any{"ids": ids, "confidence": []string{string(cg.Exact), string(cg.Constrained)}}
}

// +spec=Only edited declarations or their bindings can supply Symbol evidence. A coarser packing decision cannot create a Symbol relationship.
// +link=component://docs/unit-model.md
func queryEvidence(ctx context.Context, g *cg.Graph, owners map[string][]int) ([]dependency, map[string][]cg.Relation, error) {
	params := evidenceParams(slices.Sorted(maps.Keys(owners)))
	direct, err := g.Query(ctx, `
        MATCH (s)-[r]->(t)
        WHERE s.id IN $ids AND (r.level = 'symbol' OR r.kind IN ['aliases','exports'])
          AND (t.id IN $ids OR t.kind IN ['Import','Export'])
          AND r.confidence IN $confidence
        RETURN r`, params)
	if err != nil {
		return nil, nil, fmt.Errorf("symbol dependencies: %w", err)
	}
	uses, err := g.Query(ctx, `
        MATCH (s)<-[:occurs_in]-(site)-[r:binds_to]->(t)
        WHERE s.id IN $ids AND (t.id IN $ids OR t.kind IN ['Import','Export'])
          AND r.confidence IN $confidence
        RETURN s.id AS owner, site.id AS site, r`, params)
	if err != nil {
		return nil, nil, fmt.Errorf("reference bindings: %w", err)
	}

	var edges []dependency
	pending := map[string]bool{}
	add := func(e dependency) {
		edges = append(edges, e)
		if n, ok := g.Node(e.target); ok && (n.Kind == cg.Import || n.Kind == cg.Export) {
			pending[e.target] = true
		}
	}
	for _, row := range direct {
		r := row["r"].(cg.Relation)
		add(dependency{source: r.Source, target: r.Target, kind: r.Kind, confidence: r.Confidence})
	}
	for _, row := range uses {
		site, _ := g.Node(row["site"].(string))
		kind := cg.RelationKind(site.ReferenceKind)
		if !kind.IsDependency() || site.Location == nil {
			continue
		}
		r := row["r"].(cg.Relation)
		add(dependency{source: row["owner"].(string), target: r.Target, kind: kind, confidence: r.Confidence, site: site.Location})
	}
	// Resolve only bindings reached from selected owners, including re-exports.
	aliases := map[string][]cg.Relation{}
	for len(pending) > 0 {
		ids := slices.Sorted(maps.Keys(pending))
		clear(pending)
		for _, id := range ids {
			aliases[id] = nil
		}
		rows, err := g.Query(ctx, `
            MATCH (b)-[r:aliases]->(t)
            WHERE b.id IN $ids AND r.confidence IN $confidence
            RETURN r, t.kind AS kind`, evidenceParams(ids))
		if err != nil {
			return nil, nil, fmt.Errorf("import aliases: %w", err)
		}
		for _, row := range rows {
			r := row["r"].(cg.Relation)
			aliases[r.Source] = append(aliases[r.Source], r)
			if _, done := aliases[r.Target]; !done && (row["kind"] == string(cg.Import) || row["kind"] == string(cg.Export)) {
				pending[r.Target] = true
			}
		}
	}
	return edges, aliases, nil
}
