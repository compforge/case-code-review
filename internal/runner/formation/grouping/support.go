package grouping

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	cg "github.com/compforge/codegraph"
)

// +spec=`At the Symbol level, aggregate dependencies only rank existing links. Compare their support separately because both projections can cite the same original relation.`
// +link=component://docs/unit-model.md
func rankDependencies(ctx context.Context, edges []Relation, fs map[string]Fragment, before, after *cg.Graph) error {
	type pair struct{ from, to string }
	type candidate struct {
		index               int
		document, directory pair
	}
	var sides [2][]candidate
	paths := map[string]bool{}
	for i, edge := range edges {
		a, b := edge.Link.SourcePath, edge.Link.TargetPath
		if a == "" || b == "" || a == b || relationStrength(edge, fs) != 1 {
			continue
		}
		side := 1
		if edge.Before {
			side = 0
		}
		paths[a], paths[b] = true, true
		sides[side] = append(sides[side], candidate{i,
			pair{cg.DocumentID(a), cg.DocumentID(b)},
			pair{cg.DirectoryID(path.Dir(a)), cg.DirectoryID(path.Dir(b))},
		})
	}
	// No cross-file choice when all links connect the same two files.
	if len(paths) < 3 {
		return nil
	}
	var support [2]map[pair]int
	for side, g := range []*cg.Graph{before, after} {
		if len(sides[side]) == 0 {
			continue
		}
		nodes := map[string]bool{}
		for _, c := range sides[side] {
			nodes[c.document.from], nodes[c.document.to] = true, true
			if c.directory.from != c.directory.to {
				nodes[c.directory.from], nodes[c.directory.to] = true, true
			}
		}
		edges, err := dependencies(ctx, g, nodes)
		if err != nil {
			return err
		}
		support[side] = map[pair]int{}
		for _, r := range edges {
			support[side][pair{r.Source, r.Target}] = len(r.SourceRelationIDs)
		}
	}
	// Apply only after both snapshots completed, so a budget failure cannot
	// bias a merge toward the first snapshot queried.
	for side, candidates := range sides {
		for _, c := range candidates {
			edges[c.index].DocumentSupport = support[side][c.document]
			edges[c.index].DirectorySupport = support[side][c.directory]
		}
	}
	return nil
}

func dependencies(ctx context.Context, g *cg.Graph, nodes map[string]bool) ([]cg.Relation, error) {
	rows, err := g.Query(ctx, `
			MATCH (s)-[r:depends_on]->(t)
			WHERE s.id IN $ids AND t.id IN $ids AND r.confidence IN ['exact','scoped']
			RETURN r`, map[string]any{"ids": slices.Sorted(maps.Keys(nodes))})
	if err != nil {
		return nil, fmt.Errorf("query dependencies in snapshot %s: %w", g.Snapshot(), err)
	}

	out := make([]cg.Relation, 0, len(rows))
	for _, row := range rows {
		out = append(out, row["r"].(cg.Relation))
	}
	slices.SortFunc(out, func(a, b cg.Relation) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}
