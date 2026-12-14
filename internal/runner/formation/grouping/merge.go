package grouping

import (
	"context"
	"slices"
	"sort"
	"strings"

	cg "github.com/compforge/codegraph"
)

// Merge records a grouping decision; graph evidence remains in Relations.
type Merge struct {
	Strategy    string   `json:"strategy"`
	FragmentIDs []string `json:"fragment_ids"`
}

func relationStrength(e Relation, fs map[string]Fragment) int {
	if e.Link.Kind == cg.Encloses || e.Link.Kind == cg.Contains {
		return 0
	}
	if importOnly(fs[e.FromFragment]) || importOnly(fs[e.ToFragment]) {
		return 2
	}
	return 1
}

// Only imports may be shared. They never participate in semantic merges,
// so a direct lookup suffices for every eligible endpoint.
func mergeEdges(ctx context.Context, groups [][]string, edges []Relation, fs map[string]Fragment, fits func([]string) bool, accept func(Relation) bool, centers map[string]string) ([][]string, int, []Merge, error) {
	owner := map[string]int{}
	for i, g := range groups {
		for _, id := range g {
			owner[id] = i
		}
	}
	blocked := 0
	var decisions []Merge
	for _, e := range edges {
		if err := ctx.Err(); err != nil {
			return nil, 0, nil, err
		}
		i, ok := owner[e.FromFragment]
		j, found := owner[e.ToFragment]
		if !ok || !found || i == j || !accept(e) {
			continue
		}
		if centers != nil && centerOf(groups[i], centers) != "" && centerOf(groups[j], centers) != "" {
			continue
		}
		if i > j {
			i, j = j, i
		}
		ids := union(groups[i], groups[j])
		if !fits(ids) {
			blocked++
			continue
		}
		reason := string(e.Link.Kind)
		if relationStrength(e, fs) == 0 {
			reason = "contains"
		}
		decisions = append(decisions, Merge{Strategy: reason, FragmentIDs: ids})
		for _, id := range groups[j] {
			owner[id] = i
		}
		groups[i], groups[j] = ids, nil
	}
	return slices.DeleteFunc(groups, func(g []string) bool { return g == nil }), blocked, decisions, nil
}

func union(a, b []string) []string { return uniqueIDs(append(append([]string(nil), a...), b...)) }
func canonicalize(groups [][]string) {
	for _, g := range groups {
		sort.Strings(g)
	}
	sort.Slice(groups, func(i, j int) bool { return strings.Join(groups[i], "\x00") < strings.Join(groups[j], "\x00") })
}
