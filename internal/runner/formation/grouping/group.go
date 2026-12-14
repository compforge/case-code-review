package grouping

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	cg "github.com/compforge/codegraph"
	"github.com/compforge/repokit/toolkit/go"
	"github.com/qiankunli/case-code-review/internal/unit"
)

// Group retains every input Fragment and allows evidenced shared dependencies.
// +spec=`Each edit has one Fragment identity; Units may share Fragment references and merged Units deduplicate them`
// +link=component://docs/unit-model.md
func Group(ctx context.Context, fragments []Fragment, before, after *cg.Graph, opts Options) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if opts.MaxUnits < 0 || opts.MaxFiles < 0 || opts.MaxChangedLines < 0 || opts.MaxDiffSize < 0 {
		return Result{}, fmt.Errorf("unit limits must not be negative")
	}
	if opts.MaxFiles == 0 {
		opts.MaxFiles = 5
	}
	if opts.MaxChangedLines == 0 {
		opts.MaxChangedLines = 300
	}
	if opts.MaxDiffSize == 0 {
		opts.MaxDiffSize = 32000
	}
	if opts.DiffSize == nil {
		opts.DiffSize = func(s string) int { return len(s) }
	}
	fs := append([]Fragment(nil), fragments...)
	byID := map[string]Fragment{}
	byFile := map[string][]string{}
	result := Result{Fragments: fs, Units: []Unit{}, Relations: []Relation{}, Steps: []Step{}, Diagnostics: []Diagnostic{}}
	for i := range fs {
		fs[i].ID = repokit.FragmentID(fs[i])
		f := fs[i]
		if _, ok := byID[f.ID]; ok {
			return Result{}, fmt.Errorf("repeated fragment %s", f.ID)
		}
		byID[f.ID] = f
		byFile[f.Path] = append(byFile[f.Path], f.ID)
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].ID < fs[j].ID })
	for _, g := range []*cg.Graph{before, after} {
		if g != nil {
			for _, d := range g.Report().Diagnostics {
				result.Diagnostics = append(result.Diagnostics, Diagnostic{Code: d.Code, Snapshot: g.Snapshot(), Message: d.Message})
			}
		}
	}
	var err error
	var localGraphs [2]localGraph
	if !opts.FileOnly {
		var queryErr error
		localGraphs, queryErr = buildLocalGraphs(ctx, fs, before, after)
		var edges []Relation
		if queryErr == nil {
			edges, queryErr = relations(ctx, fs, localGraphs)
		}
		switch {
		case ctx.Err() != nil:
			return Result{}, ctx.Err()
		case errors.Is(queryErr, cg.ErrQueryBudget), errors.Is(queryErr, context.DeadlineExceeded):
			// A partial result cannot justify a merge. Preserve every edit and
			// make the loss of graph evidence visible in the grouping report.
			result.Diagnostics = append(result.Diagnostics, Diagnostic{Code: "grouping_query_budget", Message: queryErr.Error()})
		case queryErr != nil:
			return Result{}, queryErr
		default:
			if err := rankDependencies(ctx, edges, byID, before, after); err != nil {
				if ctx.Err() != nil {
					return Result{}, ctx.Err()
				}
				if !errors.Is(err, cg.ErrQueryBudget) && !errors.Is(err, context.DeadlineExceeded) {
					return Result{}, err
				}
				// Complete symbol evidence is still valid without the tie-break.
				result.Diagnostics = append(result.Diagnostics, Diagnostic{Code: "grouping_support_budget", Message: err.Error()})
			}
			orderRelations(edges, byID)
			result.Relations = edges
		}
	}
	edges := result.Relations
	within, centers, links, err := symbolCommunities(ctx, byID, byFile, edges)
	if err != nil {
		return Result{}, err
	}
	size := func(ids []string) (int, int64, int) {
		files := map[string]bool{}
		var lines int64
		var patches []string
		for _, id := range ids {
			f := byID[id]
			files[f.Path] = true
			lines += f.Insertions + f.Deletions
			patch := f.Diff
			if len(ids) > 1 {
				patch = "// " + f.Path + "\n" + patch
			}
			patches = append(patches, patch)
		}
		return len(files), lines, opts.DiffSize(strings.Join(patches, "\n"))
	}
	fits := func(ids []string) bool {
		// Reject cheap limits before constructing a patch or invoking a caller's
		// potentially expensive tokenizer. Exact diff size is still used if eligible.
		files := map[string]bool{}
		var lines int64
		for _, id := range ids {
			f := byID[id]
			files[f.Path] = true
			lines += f.Insertions + f.Deletions
			if len(files) > opts.MaxFiles || lines > opts.MaxChangedLines {
				return false
			}
		}
		_, _, n := size(ids)
		return n <= opts.MaxDiffSize
	}
	paths := make([]string, 0, len(byFile))
	for p := range byFile {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var groups [][]string
	blocked := 0
	for _, p := range paths {
		ids := byFile[p]
		sort.Strings(ids)
		if opts.FileOnly {
			groups = append(groups, ids)
			continue
		}
		local, n, decisions, e := localGroups(ctx, ids, byID, within, fits)
		if e != nil {
			return Result{}, e
		}
		groups = append(groups, local...)
		blocked += n
		result.Decisions = append(result.Decisions, decisions...)
	}
	canonicalize(groups)
	result.Steps = append(result.Steps, Step{Strategy: "local", InputUnits: len(fs), OutputUnits: len(groups), BudgetBlocked: blocked})
	initial := len(groups)
	var decisions []Merge
	// Resolve internal dependencies even below the count ceiling. Retain
	// cross-community links as boundaries for review or later contraction.
	if !opts.FileOnly {
		groups, blocked, decisions, err = mergeEdges(ctx, groups, within, byID, fits, func(e Relation) bool {
			return byID[e.FromFragment].Path != byID[e.ToFragment].Path && relationStrength(e, byID) < 2
		}, nil)
		if err != nil {
			return Result{}, err
		}
		result.Decisions = append(result.Decisions, decisions...)
		// A partial or weak community can otherwise strand a directly
		// connected edit in a separate review, even with spare capacity.
		var extra []Merge
		var n int
		groups, n, extra, err = mergeEdges(ctx, groups, edges, byID, fits, func(e Relation) bool {
			return centers[e.FromFragment] != centers[e.ToFragment] && relationStrength(e, byID) < 2
		}, centers)
		if err != nil {
			return Result{}, err
		}
		blocked += n
		result.Decisions = append(result.Decisions, extra...)
		result.Steps = append(result.Steps, Step{Strategy: "relations", InputUnits: initial, OutputUnits: len(groups), BudgetBlocked: blocked})
	}
	if !opts.FileOnly && opts.MaxUnits > 0 {
		initial = len(groups)
		groups, blocked, decisions, err = coalesceFiles(ctx, groups, byID, centers, fits)
		if err != nil {
			return Result{}, err
		}
		result.Decisions = append(result.Decisions, decisions...)
		result.Steps = append(result.Steps, Step{Strategy: "file", InputUnits: initial, OutputUnits: len(groups), BudgetBlocked: blocked})
	}
	if !opts.FileOnly && opts.MaxUnits > 0 && len(groups) > opts.MaxUnits {
		c := coarsener{groups: groups, fs: byID, limit: opts.MaxUnits, fits: fits, report: &result}
		if err := c.contract(ctx, links); err != nil {
			return Result{}, err
		}
		if len(c.groups) > opts.MaxUnits {
			keys := map[string]string{}
			for id, f := range byID {
				keys[id] = f.Path
			}
			if err := c.buckets(ctx, "document_locality", keys); err != nil {
				return Result{}, err
			}
		}
		for _, directory := range []bool{false, true} {
			if err := c.aggregate(ctx, localGraphs, directory); err != nil {
				return Result{}, err
			}
		}
		if len(c.groups) > opts.MaxUnits {
			if err := c.directories(ctx, opts.ComponentRoots); err != nil {
				return Result{}, err
			}
		}
		groups = c.groups
	}
	if !opts.FileOnly && opts.MaxUnits > 0 && len(groups) > opts.MaxUnits {
		initial = len(groups)
		groups, blocked, result.Merges, err = coalesce(ctx, groups, byID, localGraphs, opts.MaxUnits, fits)
		if err != nil {
			return Result{}, err
		}
		result.Steps = append(result.Steps, Step{Strategy: "namespace", InputUnits: initial, OutputUnits: len(groups), BudgetBlocked: blocked})
	}
	canonicalize(groups)
	for _, ids := range groups {
		_, _, n := size(ids)
		u := Unit{ID: unit.IDForFragments(ids), FragmentIDs: ids, DiffSize: n, BudgetExceeded: !fits(ids)}
		var members []Fragment
		for _, id := range ids {
			members = append(members, byID[id])
		}
		u.Counts = countElements(members)
		for _, id := range ids {
			if centers[id] == id {
				u.Representatives = append(u.Representatives, id)
			}
			u.Paths = append(u.Paths, byID[id].Path)
		}
		u.Paths = uniqueIDs(u.Paths)
		for _, e := range edges {
			a, b := slices.Contains(ids, e.FromFragment), slices.Contains(ids, e.ToFragment)
			if a && b {
				u.Relations = append(u.Relations, e)
			} else if a || b {
				u.Boundaries = append(u.Boundaries, e)
			}
		}
		result.Units = append(result.Units, u)
	}
	result.LimitExceeded = opts.MaxUnits > 0 && len(groups) > opts.MaxUnits
	return result, nil
}
