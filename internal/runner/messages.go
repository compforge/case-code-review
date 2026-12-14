package runner

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/harness/tool"
	"github.com/qiankunli/case-code-review/internal/language"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/runner/feature"
	"github.com/qiankunli/case-code-review/internal/unit"
	"github.com/qiankunli/case-code-review/internal/unit/sourcecontext"
)

const (
	sourceNotPreloaded   = "(not preloaded — fetch what you need via read_files)"
	unitSourcePointer    = "(see the attached file messages and visible ranges)"
	relatedSourcePointer = "(see the navigation catalog; read_files supplies exact bodies)"
	maxInitialOutlines   = 6
	maxInitialReferences = 24
	initialOutlineBudget = 12 * 1024
	priorityUnitSource   = 20
)

// +spec=Preload only current owners and uncovered current edits. A baseline coordinate never selects current source. The full Unit diff remains required.
// +link=component://docs/unit-model.md
func (a *Runner) preloadReviewFiles(ctx context.Context, u unit.Unit) (own []*msg.File, outcomes []string) {
	reader := a.reviewSourceReader()
	if reader == nil {
		return nil, nil
	}
	byPath := make(map[string][]unit.Fragment)
	for _, f := range u.Fragments {
		if f.Status != "deleted" {
			byPath[f.Path] = append(byPath[f.Path], f)
		}
	}
	for _, name := range u.Paths() {
		fragments := byPath[name]
		spans, whole := targetSpans(fragments)
		if !whole && len(spans) == 0 {
			outcomes = append(outcomes, "diff only "+name)
			continue
		}
		content, err := reader.Read(ctx, name)
		if err != nil {
			outcomes = append(outcomes, "unreadable "+name)
			continue
		}
		lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
		total := len(lines)
		// Tiny files cost little and often supply useful imports and declarations.
		small := total <= 40 && len(content) <= 4096
		if whole || small || !a.features.Enabled(feature.RangedPreload) || spans[0].Start < 1 || spans[len(spans)-1].End > total {
			spans = []language.Span{{Start: 1, End: total}}
		}
		outline, _ := a.sourceAnalyzer().FileOutline(ctx, language.Source{Path: name, Content: content})
		for _, span := range spans {
			var b strings.Builder
			fmt.Fprintf(&b, "File: %s (Total lines: %d)\n", name, total)
			if span.Start == 1 && span.End == total {
				outcomes = append(outcomes, "whole "+name)
			} else {
				fmt.Fprintf(&b, "LINE_RANGE: %d-%d\n", span.Start, span.End)
				outcomes = append(outcomes, fmt.Sprintf("ranged %s:%d-%d", name, span.Start, span.End))
			}
			for n := span.Start; n <= span.End; n++ {
				fmt.Fprintf(&b, "%d|%s\n", n, lines[n-1])
			}
			var refs []string
			for _, f := range fragments {
				for _, owner := range f.After {
					if owner.SymbolID != "" && owner.Span.Start <= span.End && owner.Span.End >= span.Start {
						refs = append(refs, owner.SymbolID)
					}
				}
			}
			structure, owners := outline.RangeContext(span.Start, span.End)
			label := "code under review"
			if len(owners) > 0 {
				label += " — owner: " + strings.Join(owners, ", ")
			}
			file := msg.NewFile(name, span.Start, span.End, total, strings.TrimSuffix(b.String(), "\n")).
				ConfigurePresentation(label, structure).
				ConfigureContext("unit", strings.Join(refs, ", ")).ConfigurePriority(priorityUnitSource)
			own = append(own, file)
		}
	}
	return own, outcomes
}

// Missing positions in an unbound target require the whole file. A deletion
// with no current owner already has its evidence in the baseline diff.
func targetSpans(fragments []unit.Fragment) (spans []language.Span, whole bool) {
	for _, f := range fragments {
		edits := f.ChangedSpans(false)
		if len(f.After) == 0 && len(edits) == 0 && f.Deletions == 0 && len(f.Before) == 0 {
			return nil, true
		}
		for _, a := range f.After {
			if (a.Path != "" && a.Path != f.Path) || a.Span.Start < 1 || a.Span.End < a.Span.Start {
				return nil, true
			}
			spans = append(spans, a.Span)
		}
		spans = append(spans, edits...)
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].Start < spans[j].Start })
	merged := spans[:0]
	for _, span := range spans {
		if n := len(merged); n > 0 && span.Start <= merged[n-1].End+1 {
			merged[n-1].End = max(merged[n-1].End, span.End)
		} else {
			merged = append(merged, span)
		}
	}
	return merged, false
}

// assembleReviewMessages keeps [system, task] as a stable prefix and appends
// every selected source range as a separate full-fidelity File message.
func (a *Runner) assembleReviewMessages(build func(unitSlot, relatedSlot string) []chat.Message, own []*msg.File, initial []msg.FileContextEntry, materials ...chat.AgentMessage) []chat.AgentMessage {
	unitSlot := sourceNotPreloaded
	if len(own) > 0 {
		unitSlot = unitSourcePointer
	}
	relatedSlot := ""
	if len(initial) > 0 {
		relatedSlot = relatedSourcePointer
	}

	out := msg.Wrap(build(unitSlot, relatedSlot))
	// Only the source-separated review task is pinned. Generic Wrap also serves
	// scan prompts that can contain whole files and must remain compressible.
	for i, message := range out {
		if wire, ok := message.(chat.Message); ok && wire.Role == chat.RoleUser && !wire.HasToolCalls() {
			out[i] = msg.Instruction{Message: wire}
		}
	}
	out = append(out, materials...)
	if len(initial) > 0 {
		out = append(out, msg.NewFileContext(initial))
	}
	for _, file := range own {
		out = append(out, file)
	}
	return out
}

// initialFileContext turns statically known relationships into a bounded
// navigation catalog. A signature locates a neighbor without claiming its body.
func (a *Runner) initialFileContext(
	ctx context.Context,
	u unit.Unit,
	usagePaths []string,
	own []*msg.File,
) ([]msg.FileContextEntry, []recording.InitialOutlineAttempt) {
	if a.reviewSourceReader() == nil {
		return nil, nil
	}
	source := make(map[string]bool)
	for _, file := range own {
		source[path.Clean(file.Path)] = true
	}

	type candidate struct{ path, reason, ref string }
	seen := make(map[string]bool)
	var candidates []candidate
	add := func(filePath, reason, ref string) {
		filePath = path.Clean(strings.TrimSpace(filePath))
		if filePath == "." || filePath == "" || source[filePath] || seen[filePath] {
			return
		}
		seen[filePath] = true
		candidates = append(candidates, candidate{path: filePath, reason: reason, ref: ref})
	}
	for _, clue := range u.Clues {
		neighbor := clue.Relation == unit.RelCaller || clue.Relation == unit.RelCallee
		if clue.Snapshot != "" || (neighbor && !a.features.Enabled(feature.NeighborSource)) {
			continue
		}
		filePath := ""
		if clue.Relation == unit.RelProject {
			filePath = clue.Ref
		} else {
			filePath, _, _ = language.SplitSymbolID(clue.Ref)
		}
		add(filePath, string(clue.Relation), clue.Ref)
	}
	for _, filePath := range usagePaths {
		add(filePath, "usage_site", "")
	}
	for _, filePath := range a.repositoryReferencePaths(u, maxInitialReferences) {
		add(filePath, "repository_reference", "")
	}

	entries := make([]msg.FileContextEntry, 0, min(len(candidates), maxInitialReferences))
	attempts := make([]recording.InitialOutlineAttempt, 0, min(len(candidates), maxInitialOutlines))
	outlineCount, outlineBytes := 0, 0
	for _, candidate := range candidates {
		if len(entries) >= maxInitialReferences {
			break
		}
		entry := msg.FileContextEntry{
			Path: candidate.path, View: msg.ViewReference,
			Reason: candidate.reason, Ref: candidate.ref,
		}
		if candidate.reason != string(unit.RelProject) {
			attempt := recording.InitialOutlineAttempt{
				Path: candidate.path, Language: outlineLanguage(candidate.path),
			}
			if outlineCount >= maxInitialOutlines {
				attempt.Outcome = "capacity_rejected"
				attempts = append(attempts, attempt)
				entries = append(entries, entry)
				continue
			}
			content, err := a.reviewSourceReader().Read(ctx, candidate.path)
			if err != nil {
				attempt.Outcome = "read_error"
				attempts = append(attempts, attempt)
				entries = append(entries, entry)
				continue
			}
			outline, outlineErr := a.sourceAnalyzer().FileOutline(ctx, language.Source{Path: candidate.path, Content: content})
			if outlineErr != nil {
				attempt.Outcome = "analysis_error"
				attempts = append(attempts, attempt)
				entries = append(entries, entry)
				continue
			}
			var rendered string
			if _, _, ok := language.SplitSymbolID(candidate.ref); ok {
				if def, found := a.sourceAnalyzer().DefinitionByID(ctx, language.Source{Path: candidate.path, Content: content}, candidate.ref); found {
					rendered = outline.RenderRange(def.Span.Start, def.Span.End)
				}
			} else {
				rendered = outline.Render()
			}
			attempt.Bytes = len(rendered)
			switch {
			case rendered == "":
				attempt.Outcome = "empty"
			case outlineBytes+len(rendered) > initialOutlineBudget:
				attempt.Outcome = "budget_rejected"
			default:
				attempt.Outcome = "admitted"
				entry.View = msg.ViewOutline
				entry.Content = rendered
				outlineCount++
				outlineBytes += len(rendered)
			}
			attempts = append(attempts, attempt)
		}
		entries = append(entries, entry)
	}
	return entries, attempts
}

func outlineLanguage(filePath string) string {
	if detected, ok := language.Detect(filePath); ok {
		return string(detected)
	}
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
}

func (a *Runner) repositoryReferencePaths(u unit.Unit, limit int) []string {
	if a.repoIndex == nil || limit <= 0 {
		return nil
	}
	type rankedPath struct {
		path  string
		score int
	}
	var ranked []rankedPath
	scores := map[string]int{}
	seen := map[string]bool{}
	index := &language.RepositoryIndex{Graph: a.repoIndex.Graph}
	for _, id := range u.AllSymbols() {
		for _, use := range index.UsesOf(id) {
			if seen[use.ID] {
				continue
			}
			seen[use.ID] = true
			scores[use.Location.Path]++
		}
	}
	for path, score := range scores {
		ranked = append(ranked, rankedPath{path, score})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].path < ranked[j].path
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]string, len(ranked))
	for i := range ranked {
		out[i] = ranked[i].path
	}
	return out
}

// renderUsageSites selects CodeGraph references to the unit's changed
// symbols and renders a `path:line: text` blast-radius map for {{usage_sites}},
// plus the site count for the unit's debrief. Each Unit uses the feature gate
// and result caps independently. Returns "" when gated off
// or nothing was found.
func (a *Runner) renderUsageSites(u unit.Unit) (string, int, []string) {
	if !a.features.Enabled(feature.UsageSites) {
		return "", 0, nil
	}
	symbols := u.GraphNodes(a.sourceAnalyzer().Repository())
	if len(symbols) == 0 {
		return "", 0, nil
	}
	exclude := map[string]bool{}
	for _, p := range u.Paths() {
		exclude[p] = true
	}
	usages := sourcecontext.FindUsages(a.sourceAnalyzer(), symbols, exclude)
	if len(usages) == 0 {
		return "", 0, nil
	}
	var b strings.Builder
	last := ""
	seenPaths := make(map[string]bool)
	var paths []string
	for _, us := range usages {
		if us.Symbol != last {
			fmt.Fprintf(&b, "`%s`:\n", us.Symbol)
			last = us.Symbol
		}
		fmt.Fprintf(&b, "  %s:%d: %s\n", us.File, us.Line, us.Text)
		if !seenPaths[us.File] {
			seenPaths[us.File] = true
			paths = append(paths, us.File)
		}
	}
	return strings.TrimRight(b.String(), "\n"), len(usages), paths
}

// Review preparation uses the captured input even without an executable tool registry.
func (a *Runner) reviewSourceReader() *tool.FileReader {
	if a.afterSource != nil {
		return &tool.FileReader{Snapshot: a.afterSource}
	}
	return a.fileReader()
}
