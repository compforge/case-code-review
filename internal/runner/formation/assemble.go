package formation

import (
	"context"
	"slices"
	"sort"
	"strings"

	cg "github.com/compforge/codegraph"
	repokit "github.com/compforge/repokit/toolkit/go"
	"github.com/qiankunli/case-code-review/internal/language"
	"github.com/qiankunli/case-code-review/internal/llm"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/runner/formation/grouping"
	"github.com/qiankunli/case-code-review/internal/unit"
)

const DefaultGroupDiffTokens = 8000
const maxGroupFiles = 5

func formReviewUnits(config Config, tokenLimit int) ([]unit.Unit, error) {
	ctx := config.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, finish := recording.Begin(ctx, "unit.grouping")
	changes := config.Changes
	if changes == nil {
		changes = config.Diff.Changes
	}
	selected := make([]repokit.Change, 0, len(changes))
	paths := map[string]bool{}
	for _, ch := range changes {
		if config.Exclude != nil && config.Exclude(ch) {
			continue
		}
		paths[ch.Path()] = true
		selected = append(selected, ch)
	}
	// A limit below the selected file count allows larger communities. Changed lines
	// and the token budget remain hard limits for every proposed merge.
	maxUnits := len(paths)
	maxFiles := maxGroupFiles
	if config.MaxUnits > 0 {
		maxUnits = min(maxUnits, config.MaxUnits)
		if maxUnits < len(paths) {
			maxFiles = len(paths)
		}
	}
	// Keep the exact selection, including separate delete/add records at one path.
	diff := config.Diff
	diff.Changes = selected
	split, err := repokit.SplitDiff(ctx, diff)
	if err != nil {
		finish(err)
		return nil, err
	}
	var before, after *cg.Graph
	if config.CallChain && len(split.Fragments) > 0 {
		if config.Before != nil && slices.ContainsFunc(selected, func(c repokit.Change) bool { return !c.IsNew }) {
			before = config.Before.Repository().Graph
		}
		if config.Analyzer != nil && slices.ContainsFunc(selected, func(c repokit.Change) bool { return !c.IsDeleted }) {
			after = config.Analyzer.Repository().Graph
		}
	}
	result, err := grouping.Group(ctx, split.Fragments, before, after, grouping.Options{
		FileOnly: !config.CallChain, MaxUnits: maxUnits, MaxFiles: maxFiles, ComponentRoots: config.ComponentRoots,
		MaxChangedLines: 300, MaxDiffSize: tokenLimit, DiffSize: llm.CountTokens,
	})
	if err != nil {
		finish(err)
		return nil, err
	}
	fragments, err := unit.BindFragments(ctx, result.Fragments, selected, config.RepoDir, config.Analyzer, config.Before)
	if err != nil {
		finish(err)
		return nil, err
	}
	byID := map[string]unit.Fragment{}
	for _, f := range fragments {
		byID[unit.FragmentID(f)] = f
	}
	report := GroupingReport{InitialUnits: len(paths), MaxUnits: maxUnits, Diagnostics: result.Diagnostics}
	for _, diag := range split.Diagnostics {
		report.Diagnostics = append(report.Diagnostics, grouping.Diagnostic(diag))
	}
	for _, s := range result.Steps {
		step := GroupingStep{Strategy: s.Strategy, InputUnits: s.InputUnits, OutputUnits: s.OutputUnits, BudgetBlocked: s.BudgetBlocked}
		if s.Strategy == "namespace" {
			for _, m := range result.Merges {
				ref := language.NamespaceRef{Snapshot: m.Snapshot, NodeID: m.Namespace}
				for _, g := range []*cg.Graph{before, after} {
					if g != nil && g.Snapshot() == m.Snapshot {
						if n, ok := g.Node(m.Namespace); ok {
							ref.Name = n.Name
						}
					}
				}
				step.Merges = append(step.Merges, GroupingMerge{Namespace: ref, Targets: m.FragmentIDs, Paths: m.Proofs})
			}
		}
		report.Steps = append(report.Steps, step)
		if config.OnStep != nil {
			config.OnStep(ctx, step)
		}
	}
	var out []unit.Unit
	for _, formed := range result.Units {
		// Review policy applies after grouping so imports can still join code Units.
		if onlyImportElements(formed.Counts) {
			continue
		}
		var fs []unit.Fragment
		for _, id := range formed.FragmentIDs {
			fs = append(fs, byID[id])
		}
		u := unit.NewRelatedUnit(fs)
		u.Counts = formed.Counts
		var entries []string
		for _, id := range formed.Representatives {
			f := byID[id]
			elements := f.After
			if len(elements) == 0 {
				elements = f.Before
			}
			if len(elements) > 0 && elements[0].SymbolID != "" {
				entries = append(entries, elements[0].SymbolID)
				if len(entries) == 8 {
					break
				}
			}
		}
		if len(entries) > 0 {
			u.Clues = append(u.Clues, unit.Clue{Kind: unit.ClueDependency, Relation: unit.RelSelf, Text: "Community entry points: " + strings.Join(entries, ", ")})
		}
		u.Grouping = formed.Relations
		u.Boundaries = formed.Boundaries
		u.DiffTokens = formed.DiffSize
		u.BudgetExceeded = formed.BudgetExceeded || u.DiffTokens > tokenLimit
		if len(u.Paths()) == 1 {
			u.Scope, u.Formed = unit.ScopeFile, unit.FormedFile
		}
		out = append(out, u)
	}
	if len(out) != len(result.Units) {
		step := GroupingStep{Strategy: "skip_import_only", InputUnits: len(result.Units), OutputUnits: len(out)}
		report.Steps = append(report.Steps, step)
		if config.OnStep != nil {
			config.OnStep(ctx, step)
		}
	}
	report.FinalUnits = len(out)
	report.LimitExceeded = maxUnits > 0 && len(out) > maxUnits
	if config.OnGrouped != nil {
		config.OnGrouped(report)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	finish(nil)
	return out, nil
}

// Empty counts also qualify: review eligibility uses import count == total count.
// WARNING: this is a scope policy, not proof of unchanged behavior. Side-effect
// imports, initialization registration and dependency replacements can be skipped.
func onlyImportElements(counts repokit.ElementCounts) bool {
	imports, total := 0, 0
	for _, side := range []map[repokit.ElementKind]int{counts.Before, counts.After} {
		for kind, count := range side {
			total += count
			if kind == repokit.ElementImport {
				imports += count
			}
		}
	}
	return imports == total
}
