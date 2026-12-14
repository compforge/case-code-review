package grouping

import (
	"context"

	cg "github.com/compforge/codegraph"
	"github.com/compforge/repokit/toolkit/go"
)

// fragmentNodes is a grouping-time association, never stored on Fragment.
// Names alone cannot bind two source regions. Matching uses the same version,
// file and declaration span. Unknown edits stay unbound.
func fragmentNodes(f Fragment, declarations map[string][]cg.Node, before bool) []string {
	elements, path := f.After, f.Path
	if before {
		elements, path = f.Before, f.OldPath
	}
	var ids []string
	for _, e := range elements {
		for _, n := range declarations[path] {
			l := n.Location
			if l.StartByte >= e.StartByte && l.EndByte <= e.EndByte && (e.Kind != repokit.ElementImport || n.Kind == cg.Import) {
				// Nested declarations belong to their own fragment when they changed.
				// Bind the matching named declaration rather than every contained node.
				if e.Name != "" && n.QualifiedName != e.Name && n.Name != e.Name {
					continue
				}
				ids = append(ids, n.ID)
			}
		}
	}
	return uniqueIDs(ids)
}

// localGraph projects one immutable snapshot onto the edited declarations.
// Unchanged aliases and package owners remain queryable in the source graph.
// +link=component://docs/unit-model.md
type localGraph struct {
	source *cg.Graph
	owners map[string][]int    // node ID -> indices in the sorted fragment list
	nodes  map[string][]string // fragment ID -> node IDs for namespace queries
}

// A comparison uses the same side order for binding, evidence and namespace packing.
func buildLocalGraphs(ctx context.Context, fs []Fragment, before, after *cg.Graph) ([2]localGraph, error) {
	var graphs [2]localGraph
	for side, g := range []*cg.Graph{before, after} {
		local, err := buildLocalGraph(ctx, fs, g, side == 0)
		if err != nil {
			return [2]localGraph{}, err
		}
		graphs[side] = local
	}
	return graphs, nil
}

func buildLocalGraph(ctx context.Context, fs []Fragment, g *cg.Graph, before bool) (localGraph, error) {
	local := localGraph{source: g}
	if g == nil {
		return local, nil
	}
	paths := map[string]bool{}
	for _, f := range fs {
		ref, path, elements := f.AfterRef, f.Path, f.After
		if before {
			ref, path, elements = f.BeforeRef, f.OldPath, f.Before
		}
		if ref != "" && ref != g.Snapshot() {
			return localGraph{}, &snapshotError{ref, g.Snapshot()}
		}
		if len(elements) > 0 {
			paths[path] = true
		}
	}
	if len(paths) == 0 {
		return local, nil
	}
	// Index the published nodes once. Listing all declarations in the selected
	// files via Cypher can exhaust the row limit before querying a single edge.
	declarations := map[string][]cg.Node{}
	for _, n := range g.Nodes() {
		if n.Location != nil && paths[n.Location.Path] && !n.Kind.IsOccurrence() && n.Kind != cg.DocumentNodeKind {
			declarations[n.Location.Path] = append(declarations[n.Location.Path], n)
		}
	}
	local.nodes = map[string][]string{}
	local.owners = map[string][]int{}
	for i, f := range fs {
		if err := ctx.Err(); err != nil {
			return localGraph{}, err
		}
		ids := fragmentNodes(f, declarations, before)
		local.nodes[f.ID] = ids
		for _, id := range ids {
			local.owners[id] = append(local.owners[id], i)
		}
	}
	return local, nil
}
