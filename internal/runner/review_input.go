package runner

import (
	"context"
	"strings"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/runner/feature"
	"github.com/qiankunli/case-code-review/internal/runner/prcomment"
	"github.com/qiankunli/case-code-review/internal/unit"
	"github.com/qiankunli/case-code-review/internal/unit/change"
)

// reviewInput is preparation for a Unit's execution, shared with dry-run.
// It owns no second review state; all facts are read from the captured input and Unit.
type reviewInput struct {
	targets, dependencies                                              string
	changeFiles, specCases, rules, seeAlso, projectContext, usageSites string
	usageCount                                                         int
	documents                                                          []chat.AgentMessage
	own                                                                []*msg.File
	initial                                                            []msg.FileContextEntry
	outcomes                                                           []string
	outlineAttempts                                                    []recording.InitialOutlineAttempt
}

func (a *Runner) prepareReviewInput(ctx context.Context, u unit.Unit) reviewInput {
	paths := u.Paths()
	// Build change-files list excluding this Unit's own file(s) — all member paths
	// for a cross-file call-chain Unit, the single path otherwise.
	changeFilesExcludingCurrent := a.buildChangeFilesExcept(paths...)

	// Render this unit's found context (clues) into the prompt blocks.
	promptClues, documents := separateClueDocuments(u.Clues)
	specCases, specRules, seeAlso := renderClues(promptClues)
	projectContext := renderProjectContext(u.Clues)
	// Pre-grep where else the repo references the changed symbols ({{usage_sites}}).
	usageSites, usageCount, usagePaths := a.renderUsageSites(u)
	// Per-function @rule (from clues) augments the path-glob rule.json criteria;
	// both flow into {{system_rule}} (plan + main).
	rule := a.unitRules(paths)
	if specRules != "" {
		if rule != "" {
			rule += "\n"
		}
		rule += specRules
	}

	own, outcomes := a.preloadReviewFiles(ctx, u)
	initial, attempts := a.initialFileContext(ctx, u, usagePaths, own)
	return reviewInput{
		targets: strings.Join(paths, "\n"), dependencies: renderDependencies(u.Clues),
		changeFiles: changeFilesExcludingCurrent, specCases: specCases, rules: rule, seeAlso: seeAlso,
		projectContext: projectContext, usageSites: usageSites, usageCount: usageCount, documents: documents,
		own: own, initial: initial, outcomes: outcomes, outlineAttempts: attempts,
	}
}

// Resolve each target under the existing per-path precedence. Equal checklists
// share one block without extending their scope to other members of the Unit.
// +spec=Each target keeps its applicable path rules even when Formation joins several files.
// +link=component://docs/review-pipeline.md
func (a *Runner) unitRules(paths []string) string {
	var order []string
	members := map[string][]string{}
	for _, path := range paths {
		rule := a.resolveSystemRule(strings.ToLower(path))
		if rule == "" {
			continue
		}
		if len(members[rule]) == 0 {
			order = append(order, rule)
		}
		members[rule] = append(members[rule], path)
	}
	var blocks []string
	for _, rule := range order {
		if len(members[rule]) == len(paths) {
			return rule
		}
		blocks = append(blocks, "Apply only to "+strings.Join(members[rule], ", ")+"\n"+rule)
	}
	return strings.Join(blocks, "\n\n")
}

func renderDependencies(clues []unit.Clue) string {
	var blocks []string
	for _, c := range clues {
		if c.Kind != unit.ClueDependency {
			continue
		}
		label := "Within this Unit"
		if c.Relation == unit.RelUsed {
			label = "Across the Unit boundary (context only)"
		}
		blocks = append(blocks, label+"\n"+c.Text)
	}
	return strings.Join(blocks, "\n")
}

// Plan and R1 consume the same scope. Custom templates may still use the
// current_file_path placeholder, which now carries all Unit paths.
func (a *Runner) unitFields(input reviewInput, diff string, fields ...string) *strings.Replacer {
	// Expand once so template-like text inside a patch, rule or plan stays literal.
	return strings.NewReplacer(append(fields,
		"{{current_system_date_time}}", a.currentDate,
		"{{unit_paths}}", input.targets, "{{current_file_path}}", input.targets,
		"{{unit_dependencies}}", input.dependencies,
		"{{system_rule}}", input.rules, "{{change_files}}", input.changeFiles,
		"{{diff}}", diff, "{{requirement_background}}", a.args.Background)...)
}

func (a *Runner) reviewMessages(u unit.Unit, input reviewInput, planResult string) []chat.AgentMessage {
	rawMsgs := a.args.Template.MainTask.Messages
	materials := []chat.AgentMessage{reviewDiffMessage(u)}
	// Opt in at template level. Older custom prompts keep their inline fields.
	for _, m := range rawMsgs {
		if strings.Contains(m.Content, "{{unit_materials}}") {
			materials = append(materials, input.sections(a.repoMap)...)
			break
		}
	}
	buildMessages := func(unitSource, relatedSource string) []chat.Message {
		fields := a.unitFields(input, "(provided as a separate review diff message)",
			"{{unit_materials}}", "Review materials follow as separate messages when available.",
			"{{unit_source}}", unitSource, "{{related_source}}", relatedSource,
			"{{usage_sites}}", input.usageSites, "{{spec_cases}}", input.specCases,
			"{{project_context}}", input.projectContext, "{{see_also}}", input.seeAlso,
			"{{repo_map}}", a.repoMap, "{{plan_guidance}}", planResult)
		messages := make([]chat.Message, 0, len(rawMsgs))
		for _, m := range rawMsgs {
			content := m.Content
			if planResult == "" {
				content = stripEmptyPlanBlock(content)
			}
			content = fields.Replace(content)
			messages = append(messages, chat.Message{Role: chat.Role(m.Role), Content: []chat.ContentBlock{chat.TextBlock(content)}})
		}
		return messages
	}

	domain := a.assembleReviewMessages(buildMessages, input.own, input.initial, materials...)
	domain = append(domain, input.documents...)
	if comments := a.reviewComments().Render(); comments != "" {
		domain = append(domain, msg.Text("user", comments))
	}
	return domain
}

func reviewDiffMessage(u unit.Unit) *msg.Diff {
	var sources []msg.SourceArtifact
	for _, fragment := range u.Fragments {
		before := msg.SourceArtifact{Path: fragment.OldPath, Snapshot: msg.SnapshotBaseline}
		if before.Path == "" {
			before.Path = fragment.Path
		}
		after := msg.SourceArtifact{Path: fragment.Path, Snapshot: msg.SnapshotCurrent}
		for _, hunk := range change.ParseHunks(fragment.Diff) {
			oldLine, newLine := hunk.OldStart, hunk.NewStart
			for _, line := range hunk.Lines {
				if line.Type != change.HunkAdded {
					before.Lines = append(before.Lines, msg.SourceArtifactLine{Number: oldLine, Text: line.Content})
					oldLine++
				}
				if line.Type != change.HunkDeleted {
					after.Lines = append(after.Lines, msg.SourceArtifactLine{Number: newLine, Text: line.Content})
					newLine++
				}
			}
		}
		if len(before.Lines) > 0 {
			sources = append(sources, before)
		}
		if len(after.Lines) > 0 {
			sources = append(sources, after)
		}
	}
	return msg.NewDiff(u.Paths(), u.Diff()).ConfigurePresentation("Review diff ("+u.ID+")", 30).ConfigureReviewSource(sources)
}

func (a *Runner) reviewComments() prcomment.Snapshot {
	if !a.features.Enabled(feature.History) {
		return nil
	}
	return a.args.PRComments
}
