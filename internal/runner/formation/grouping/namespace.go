package grouping

import (
	"context"

	cg "github.com/compforge/codegraph"
)

type NamespaceMerge struct {
	Snapshot    string    `json:"snapshot"`
	Namespace   string    `json:"namespace"`
	FragmentIDs []string  `json:"fragment_ids"`
	Proofs      []cg.Path `json:"proofs"`
}

type namespaceKey struct{ snapshot, id string }

func coalesce(ctx context.Context, groups [][]string, fs map[string]Fragment, graphs [2]localGraph, limit int, fits func([]string) bool) ([][]string, int, []NamespaceMerge, error) {
	scopes := map[string]map[namespaceKey]cg.NamespaceMatch{}
	heights := map[namespaceKey]int{}
	for id, f := range fs {
		if err := ctx.Err(); err != nil {
			return nil, 0, nil, err
		}
		local, path := graphs[1], f.Path
		if len(f.After) == 0 && len(f.Before) > 0 || f.Status == "deleted" {
			local, path = graphs[0], f.OldPath
		}
		g := local.source
		if g == nil {
			continue
		}
		ids := local.nodes[id]
		if len(ids) == 0 {
			ids = []string{cg.DocumentID(path)}
		}
		matches, err := g.CommonNamespaces(ctx, ids, cg.NamespaceOptions{Kinds: []cg.NodeKind{cg.Package, cg.Module, cg.Namespace}, MinConfidence: cg.Exact})
		if err != nil {
			return nil, 0, nil, err
		}
		scopes[id] = map[namespaceKey]cg.NamespaceMatch{}
		for _, m := range matches {
			key := namespaceKey{g.Snapshot(), m.Node.ID}
			scopes[id][key] = m
			if _, ok := heights[key]; !ok {
				ancestors, e := g.NamespaceAncestors(ctx, m.Node.ID, cg.NamespaceOptions{Kinds: []cg.NodeKind{cg.Package, cg.Module, cg.Namespace}, MinConfidence: cg.Exact})
				if e != nil {
					return nil, 0, nil, e
				}
				heights[key] = len(ancestors)
			}
		}
	}
	return mergeNamespaceGroups(ctx, groups, scopes, heights, limit, fits)
}
