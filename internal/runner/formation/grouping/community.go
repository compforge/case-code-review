package grouping

import (
	"context"
	"maps"
	"slices"

	cg "github.com/compforge/codegraph"
)

// +spec=Only communities with more internal than external weighted degree can anchor a group. Import bindings never bridge their users.
// +link=component://docs/unit-model.md
func communityCenters(ctx context.Context, ids []string, links []cg.CommunityLink, nets [][]string) (map[string]string, error) {
	centers := map[string]string{}
	if len(links) == 0 {
		return centers, nil
	}
	result, err := cg.DiscoverCommunitiesWithOptions(ctx, ids, links, cg.CommunityOptions{
		Policy: cg.CommunityPolicy{Nets: nets},
	})
	if err != nil {
		return nil, err
	}
	for _, c := range result.Communities {
		if 2*c.InternalWeight <= c.BoundaryWeight {
			continue
		}
		for _, id := range c.Members {
			centers[id] = c.Representative
		}
	}
	return centers, nil
}

// Preserve all directed evidence for clues and boundary reporting. Only the
// edges used to join edited declarations are constrained by the partition.
func symbolCommunities(ctx context.Context, fs map[string]Fragment, byFile map[string][]string, edges []Relation) ([]Relation, map[string]string, []cg.CommunityLink, error) {
	var links []cg.CommunityLink
	for _, e := range edges {
		if strength := relationStrength(e, fs); strength == 0 || strength == 1 && e.Link.Kind.IsDependency() {
			links = append(links, communityLink(e))
		}
	}
	// Same-file nets refine a partition without inventing dependencies.
	var nets [][]string
	for _, ids := range byFile {
		if len(ids) > 1 {
			nets = append(nets, ids)
		}
	}
	centers, err := communityCenters(ctx, slices.Collect(maps.Keys(fs)), links, nets)
	if err != nil {
		return nil, nil, nil, err
	}
	var within []Relation
	for _, e := range edges {
		if relationStrength(e, fs) == 2 || centers[e.FromFragment] == centers[e.ToFragment] {
			within = append(within, e)
		}
	}
	return within, centers, links, nil
}

// Only the piece retaining the representative anchors a community after
// capacity splits. Other pieces can still follow a direct dependency.
func centerOf(ids []string, centers map[string]string) string {
	for _, id := range ids {
		if c := centers[id]; c == id {
			return c
		}
	}
	return ""
}
