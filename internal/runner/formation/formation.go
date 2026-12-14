// Package formation turns captured changes and caller policy into Units consumed by
// Unit Review. RepoKit splits the edits. Formation groups them and attaches review clues.
package formation

import (
	"context"
	"fmt"
	"strings"

	"github.com/compforge/go-stdx/slicesx"
	"github.com/compforge/repokit/toolkit/go"
	"github.com/qiankunli/case-code-review/internal/language"
	"github.com/qiankunli/case-code-review/internal/unit"
	"github.com/qiankunli/case-code-review/internal/unit/change"
)

// Config supplies the rules and knowledge sources needed to form Units. The
// zero value keeps relation grouping off and uses default cross-file merge budgets.
type Config struct {
	Context        context.Context
	MaxUnits       int
	ComponentRoots map[string]string
	OnStep         func(context.Context, GroupingStep)
	OnGrouped      func(GroupingReport)
	RepoDir        string
	// Exclude runs before splitting and counting selected files.
	Exclude         func(change.Change) bool
	Changes         []change.Change
	Diff            repokit.DiffReport
	Finders         []unit.ClueFinder
	CostlyFinders   []unit.ClueFinder
	Analyzer        *language.Analyzer
	Before          *language.Analyzer
	GroupDiffTokens int
	CallChain       bool
}

// Form partitions the selected edits within review budgets.
// Clues are gathered only after the final scope is known.
//
// +spec=`Each edit has one Fragment identity; review Units can share evidenced imports and preserve explicit grouping limits`
func Form(config Config) ([]unit.Unit, error) {
	if config.Analyzer == nil && config.RepoDir != "" {
		config.Analyzer = language.NewAnalyzer(config.RepoDir)
	}
	tokenLimit := config.GroupDiffTokens
	if tokenLimit <= 0 {
		tokenLimit = DefaultGroupDiffTokens
	}
	units, err := formReviewUnits(config, tokenLimit)
	if err != nil {
		return nil, err
	}
	for i := range units {
		units[i].Clues = append(findClues(units[i], config.Finders, config.CostlyFinders), units[i].Clues...)
		u := &units[i]
		u.Clues = append(u.Clues, dependencyClues(u.Grouping, unit.RelSelf)...)
		u.Clues = append(u.Clues, dependencyClues(u.Boundaries, unit.RelUsed)...)
	}
	return units, nil
}

func findClues(
	reviewUnit unit.Unit,
	finders []unit.ClueFinder,
	costlyFinders []unit.ClueFinder,
) []unit.Clue {
	var clues []unit.Clue
	for _, finder := range finders {
		clues = append(clues, finder.Find(reviewUnit)...)
	}
	for _, finder := range costlyFinders {
		clues = append(clues, finder.Find(reviewUnit)...)
	}
	return slicesx.UniqBy(clues, func(clue unit.Clue) string {
		return strings.Join([]string{string(clue.Relation), string(clue.Kind), clue.Ref, clue.Snapshot, clue.Text}, "\x00")
	})
}

// Keep separate limits so internal links cannot crowd out a cut dependency.
// Evidence is already ranked by Formation. Snapshot-local IDs stay in the trace.
// +link=component://docs/unit-model.md
func dependencyClues(edges []unit.GroupingEvidence, relation unit.Relation) []unit.Clue {
	const limit = 8
	if len(edges) == 0 {
		return nil
	}
	endpoint := func(path, name string) string {
		if name == "" {
			return path
		}
		return language.SymbolID(path, "", name)
	}
	var lines []string
	seen := map[string]bool{}
	for _, edge := range edges {
		link := edge.Link
		side := "after"
		if edge.Before {
			side = "before"
		}
		line := fmt.Sprintf("%s %s -[%s, %s]-> %s", side, endpoint(link.SourcePath, edge.SourceName), link.Kind, link.Confidence, endpoint(link.TargetPath, edge.TargetName))
		if seen[line] {
			continue
		}
		seen[line] = true
		if len(lines) < limit {
			lines = append(lines, line)
		}
	}
	if len(seen) > limit {
		lines = append(lines, fmt.Sprintf("… %d additional links in the grouping trace", len(seen)-limit))
	}
	return []unit.Clue{{Kind: unit.ClueDependency, Relation: relation, Text: strings.Join(lines, "\n")}}
}
