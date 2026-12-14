// Package grouping partitions captured fragments into capacity-bounded review units.
package grouping

import (
	"context"
	"sort"

	cg "github.com/compforge/codegraph"
	"github.com/compforge/repokit/toolkit/go"
	"github.com/qiankunli/case-code-review/internal/unit"
)

type Fragment = repokit.Fragment
type Change = repokit.Change
type Relation = unit.GroupingEvidence

// Unit is a set of references to Fragments, with reasons for grouping and cuts.
type Unit struct {
	Counts         repokit.ElementCounts `json:"counts"`
	ID             string                `json:"id"`
	FragmentIDs    []string              `json:"fragment_ids"`
	Paths          []string              `json:"paths"`
	Relations      []Relation            `json:"relations,omitempty"`
	Boundaries     []Relation            `json:"boundaries,omitempty"`
	DiffSize       int                   `json:"diff_size"`
	BudgetExceeded bool                  `json:"budget_exceeded"`
}

// Options controls grouping, not execution. Zero size limits use defaults;
// MaxUnits is a soft upper bound, never a stopping rule for semantic merges.
// A positive bound enables file packing and, if still over the bound, namespace
// packing. Zero leaves unrelated file/namespace groups separate.
// DiffSize defaults to UTF-8 bytes and may
// be supplied by a consumer with a different context accounting unit.
type Options struct {
	FileOnly        bool
	MaxUnits        int
	MaxFiles        int
	MaxChangedLines int64
	MaxDiffSize     int
	DiffSize        func(string) int
}

type Step struct {
	Strategy      string `json:"strategy"`
	InputUnits    int    `json:"input_units"`
	OutputUnits   int    `json:"output_units"`
	BudgetBlocked int    `json:"budget_blocked,omitempty"`
}

type Diagnostic struct {
	Code     string `json:"code"`
	Path     string `json:"path,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	Message  string `json:"message"`
}

type Result struct {
	Fragments   []Fragment       `json:"fragments"`
	Units       []Unit           `json:"units"`
	Relations   []Relation       `json:"relations"`
	Steps       []Step           `json:"steps"`
	Decisions   []Merge          `json:"decisions,omitempty"`
	Merges      []NamespaceMerge `json:"merges,omitempty"`
	Diagnostics []Diagnostic     `json:"diagnostics"`

	LimitExceeded bool `json:"limit_exceeded"`
}

// Input reuses caller-owned immutable graphs. Each graph and source side must
// describe the same captured version; a missing graph retains file-level edits.
type Input struct {
	Changes       []Change
	Before, After *cg.Graph
	Options       Options
}

// Form splits changes and then groups their unique Fragments.
func Form(ctx context.Context, in Input) (Result, error) {
	var fs []Fragment
	for _, ch := range in.Changes {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		f, err := repokit.SplitChange(ctx, ch)
		if err != nil {
			return Result{}, err
		}
		fs = append(fs, f...)
	}
	return Group(ctx, fs, in.Before, in.After, in.Options)
}

func locationSpan(l cg.Location) repokit.SourceSpan {
	end := l.EndLine
	if l.EndColumn == 1 && end > l.Line {
		end--
	}
	return repokit.SourceSpan{Start: l.Line, End: max(l.Line, end)}
}

func uniqueIDs(ids []string) []string {
	sort.Strings(ids)
	out := ids[:0]
	for _, id := range ids {
		if len(out) == 0 || out[len(out)-1] != id {
			out = append(out, id)
		}
	}
	return out
}

// A declaration edited in multiple hunks contributes once on each side.
// Keep RepoKit's classification for edits without a source owner.
func countElements(fs []Fragment) repokit.ElementCounts {
	counts := repokit.ElementCounts{Before: map[repokit.ElementKind]int{}, After: map[repokit.ElementKind]int{}}
	for side, totals := range []map[repokit.ElementKind]int{counts.Before, counts.After} {
		seen := map[repokit.SourceElement]bool{}
		for _, f := range fs {
			elements := f.After
			if side == 0 {
				elements = f.Before
			}
			if len(elements) == 0 {
				c := f.Counts()
				unbound := c.After
				if side == 0 {
					unbound = c.Before
				}
				for kind, n := range unbound {
					totals[kind] += n
				}
			}
			for _, e := range elements {
				if !seen[e] {
					seen[e] = true
					totals[e.Kind]++
				}
			}
		}
	}
	return counts
}
