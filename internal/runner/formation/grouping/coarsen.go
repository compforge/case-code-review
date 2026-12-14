package grouping

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"maps"
	"path"
	"slices"
	"strings"

	cg "github.com/compforge/codegraph"
	"github.com/qiankunli/case-code-review/internal/unit"
)

// coarsener only joins whole groups. Constraints and stopping policy belong
// here, while CodeGraph owns the weighted partition of each projection.
type coarsener struct {
	groups [][]string
	fs     map[string]Fragment
	limit  int
	fits   func([]string) bool
	report *Result
}

// +spec=Contract accepted groups and rerun Leiden only while above the ceiling. Each successful round removes at least one vertex.
// +link=component://docs/unit-model.md
func (c *coarsener) contract(ctx context.Context, links []cg.CommunityLink) error {
	for len(c.groups) > c.limit && len(links) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		positions := make(map[string]int, len(c.groups))
		owner := make(map[string]string, len(c.fs))
		for i, group := range c.groups {
			id := unit.IDForFragments(group)
			positions[id] = i
			for _, f := range group {
				owner[f] = id
			}
		}
		ids, projected, err := cg.ContractCommunities(ctx, owner, links)
		if err != nil {
			return err
		}
		if len(projected) == 0 {
			break
		}
		centers, err := communityCenters(ctx, ids, projected, nil)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Contracted sums can exceed the Leiden adapter's weight range.
			// Keep the exact links for boundary packing even without a partition.
			c.report.Diagnostics = append(c.report.Diagnostics, Diagnostic{Code: "grouping_contracted_partition", Message: err.Error()})
		}
		// Stable sorting retains canonical endpoint order for equal weights.
		slices.SortStableFunc(projected, func(a, b cg.CommunityLink) int {
			return cmp.Compare(b.EffectiveWeight(), a.EffectiveWeight())
		})
		var inside, boundary [][2]int
		for _, link := range projected {
			a, b := link.Source, link.Target
			i, j := positions[a], positions[b]
			pair := [2]int{min(i, j), max(i, j)}
			if centers[a] != "" && centers[a] == centers[b] {
				inside = append(inside, pair)
			} else {
				boundary = append(boundary, pair)
			}
		}
		initial := len(ids)
		if err := c.pack(ctx, "community", slices.Values(inside)); err != nil {
			return err
		}
		if initial == len(c.groups) && len(boundary) > 0 {
			if err := c.pack(ctx, "symbol_boundary", slices.Values(boundary)); err != nil {
				return err
			}
		}
		if initial == len(c.groups) {
			break
		}
	}
	return nil
}

// Edges within a community may form a chain. Track the current endpoints
// so each accepted merge rechecks the capacity of the complete group.
func (c *coarsener) pack(ctx context.Context, level string, pairs iter.Seq[[2]int]) error {
	step := Step{Strategy: level, InputUnits: len(c.groups), OutputUnits: len(c.groups)}
	parent := make([]int, len(c.groups))
	for i := range parent {
		parent[i] = i
	}
	find := func(i int) int {
		for i != parent[i] {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for p := range pairs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if step.OutputUnits <= c.limit {
			break
		}
		i, j := find(p[0]), find(p[1])
		if i == j {
			continue
		}
		ids := union(c.groups[i], c.groups[j])
		if !c.fits(ids) {
			step.BudgetBlocked++
			continue
		}
		c.groups[i], c.groups[j] = ids, nil
		parent[j] = i
		step.OutputUnits--
		c.report.Decisions = append(c.report.Decisions, Merge{Strategy: level, FragmentIDs: ids})
	}
	c.groups = slices.DeleteFunc(c.groups, func(g []string) bool { return g == nil })
	if step.OutputUnits < step.InputUnits || step.BudgetBlocked > 0 {
		c.report.Steps = append(c.report.Steps, step)
	}
	return ctx.Err()
}

// A whole group must have a single unambiguous destination. Generate
// candidate pairs lazily, especially when a component has many files.
func (c *coarsener) buckets(ctx context.Context, level string, keys map[string]string) error {
	return c.pack(ctx, level, func(yield func([2]int) bool) {
		seen := map[string][]int{}
	groups:
		for i, g := range c.groups {
			if ctx.Err() != nil {
				return
			}
			key := keys[g[0]]
			if key == "" {
				continue
			}
			for _, id := range g[1:] {
				if keys[id] != key {
					continue groups
				}
			}
			for _, j := range seen[key] {
				if !yield([2]int{j, i}) {
					return
				}
			}
			seen[key] = append(seen[key], i)
		}
	})
}

// Project one snapshot at a time. A path rename must not manufacture a
// dependency between two documents that never coexisted.
func (c *coarsener) aggregate(ctx context.Context, graphs [2]localGraph, directory bool) error {
	level := "document"
	if directory {
		level = "directory"
	}
	for _, side := range []int{1, 0} {
		g := graphs[side].source
		if g == nil || len(c.groups) <= c.limit {
			continue
		}
		keys := map[string]string{}
		selected := map[string]bool{}
		for id, f := range c.fs {
			p := f.Path
			if side == 0 {
				p = f.OldPath
			} else if f.Status == "deleted" {
				continue
			}
			if p == "" || p == "/dev/null" {
				continue
			}
			key := cg.DocumentID(p)
			if directory {
				key = cg.DirectoryID(path.Dir(p))
			}
			selected[key] = true
			keys[id] = key
		}
		if len(selected) < 2 {
			continue
		}
		edges, err := dependencies(ctx, g, selected)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !errors.Is(err, cg.ErrQueryBudget) && !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			c.report.Diagnostics = append(c.report.Diagnostics, Diagnostic{Code: "grouping_" + level + "_budget", Snapshot: g.Snapshot(), Message: err.Error()})
			continue
		}
		var links []cg.CommunityLink
		for _, e := range edges {
			links = append(links, cg.CommunityLink{Source: e.Source, Target: e.Target, Confidence: e.Confidence})
		}
		centers, err := communityCenters(ctx, slices.Collect(maps.Keys(selected)), links, nil)
		if err != nil {
			return err
		}
		for id, key := range keys {
			keys[id] = centers[key]
		}
		if err := c.buckets(ctx, level, keys); err != nil {
			return err
		}
	}
	return nil
}

// +spec=Directory locality is only a packing hint inside one identified Component. Unowned targets and cross-component groups cannot acquire a synthetic common root.
// +link=component://docs/unit-model.md
func (c *coarsener) directories(ctx context.Context, roots map[string]string) error {
	type location struct{ root, dir string }
	locations := map[string]location{}
	dirs := map[string]bool{}
	for id, f := range c.fs {
		root, ok := roots[f.Path]
		if !ok {
			continue
		}
		root = path.Clean(root)
		p := f.Path
		if root != "." {
			var inside bool
			p, inside = strings.CutPrefix(p, root+"/")
			if !inside {
				continue
			}
		}
		dir := path.Dir(p)
		locations[id] = location{root, dir}
		dirs[dir] = true
	}
	for cut := range cg.DirectoryLevels(slices.Collect(maps.Keys(dirs))) {
		if len(c.groups) <= c.limit {
			break
		}
		keys := map[string]string{}
		for id, loc := range locations {
			keys[id] = loc.root + "\x00" + cut[loc.dir]
		}
		if err := c.buckets(ctx, "directory_locality", keys); err != nil {
			return err
		}
	}
	return ctx.Err()
}
