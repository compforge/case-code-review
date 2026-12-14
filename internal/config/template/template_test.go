package template

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/qiankunli/case-code-review/internal/unit"
)

func TestLoadScanDefault_BudgetParsed(t *testing.T) {
	tpl, err := LoadScanDefault()
	if err != nil {
		t.Fatalf("LoadScanDefault: %v", err)
	}
	if tpl.MaxToolRequestTimes < 60 {
		t.Errorf("scan MaxToolRequestTimes(%d) should be >= 60", tpl.MaxToolRequestTimes)
	}
	if len(tpl.MainTask.Messages) == 0 {
		t.Fatal("scan MainTask must be populated from the embedded scan_template.json")
	}
	if tpl.MaxFileSizeBytes <= 0 {
		t.Errorf("scan MaxFileSizeBytes(%d) should be > 0 (defaults to 2 MiB in JSON)", tpl.MaxFileSizeBytes)
	}
}

func TestApplyLanguage_ScanTemplate(t *testing.T) {
	tpl, err := LoadScanDefault()
	if err != nil {
		t.Fatalf("LoadScanDefault: %v", err)
	}
	tpl.ApplyLanguage("Spanish")

	for _, m := range tpl.MainTask.Messages {
		if m.Role != "system" {
			continue
		}
		if !strings.Contains(m.Content, "Always respond in Spanish.") {
			t.Errorf("language directive missing from scan MainTask system message")
		}
	}
}

func TestLoadDefault_HasNoScanFields(t *testing.T) {
	tpl, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault: %v", err)
	}
	if len(tpl.MainTask.Messages) == 0 {
		t.Fatal("review MainTask must be populated")
	}
	if tpl.MaxToolRequestTimes <= 0 {
		t.Errorf("review MaxToolRequestTimes invalid: %d", tpl.MaxToolRequestTimes)
	}
}

func TestLoadDefault_FieldsPopulated(t *testing.T) {
	tpl, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault() error: %v", err)
	}

	if len(tpl.MainTask.Messages) != 2 {
		t.Errorf("MainTask.Messages length = %d, want 2", len(tpl.MainTask.Messages))
	}
	for i, msg := range tpl.MainTask.Messages {
		if msg.Content == "" {
			t.Errorf("MainTask.Messages[%d].Content is empty", i)
		}
	}
	if tpl.MainTask.Timeout != 120 {
		t.Errorf("MainTask.Timeout = %d, want 120", tpl.MainTask.Timeout)
	}
	if tpl.PlanTask == nil {
		t.Fatal("PlanTask is nil, expected non-nil")
	}
	if len(tpl.PlanTask.Messages) != 2 {
		t.Errorf("PlanTask.Messages length = %d, want 2", len(tpl.PlanTask.Messages))
	}
	if tpl.ReLocationTask == nil {
		t.Fatal("ReLocationTask is nil, expected non-nil")
	}
	if tpl.HypothesisReviewTask == nil {
		t.Fatal("HypothesisReviewTask is nil, expected non-nil")
	}
	if tpl.HypothesisReviewTask.Timeout != 600 {
		t.Errorf("HypothesisReviewTask.Timeout = %d, want 600", tpl.HypothesisReviewTask.Timeout)
	}
	if tpl.MaxTokens != 200000 {
		t.Errorf("MaxTokens = %d, want 200000", tpl.MaxTokens)
	}
	if tpl.MaxToolRequestTimes != 30 {
		t.Errorf("MaxToolRequestTimes = %d, want 30", tpl.MaxToolRequestTimes)
	}
	if tpl.PlanModeLineThreshold != 50 {
		t.Errorf("PlanModeLineThreshold = %d, want 50", tpl.PlanModeLineThreshold)
	}
}

func TestLoadDefault_PlaceholdersPresent(t *testing.T) {
	tpl, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault() error: %v", err)
	}

	tests := []struct {
		name        string
		content     string
		placeholder string
	}{
		{"MainTask user has Unit paths", tpl.MainTask.Messages[1].Content, "{{unit_paths}}"},
		{"MainTask user requests independent Unit materials", tpl.MainTask.Messages[1].Content, "{{unit_materials}}"},
		{"PlanTask user has Unit paths", tpl.PlanTask.Messages[1].Content, "{{unit_paths}}"},
		{"PlanTask user has Unit links", tpl.PlanTask.Messages[1].Content, "{{unit_dependencies}}"},
		{"MainTask user has diff", tpl.MainTask.Messages[1].Content, "{{diff}}"},
		{"PlanTask system has plan_tools", tpl.PlanTask.Messages[0].Content, "{{plan_tools}}"},
		{"MemoryCompression user has context", tpl.MemoryCompressionTask.Messages[1].Content, "{{context}}"},
		{"HypothesisReview user has hypothesis", tpl.HypothesisReviewTask.Messages[1].Content, "{{hypothesis}}"},
		{"HypothesisReview user has prior assessments", tpl.HypothesisReviewTask.Messages[1].Content, "{{prior_assessments}}"},
		{"HypothesisReview user has evidence paths", tpl.HypothesisReviewTask.Messages[1].Content, "{{evidence_paths}}"},
		{"ReLocation user has diff (single brace)", tpl.ReLocationTask.Messages[1].Content, "{diff}"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(tt.content, tt.placeholder) {
				t.Errorf("content does not contain %q", tt.placeholder)
			}
		})
	}
}

func TestSeverityGuideMatchesFindingLevels(t *testing.T) {
	var levels map[string]struct {
		Criterion string   `json:"criterion"`
		Examples  []string `json:"examples"`
	}
	if err := json.Unmarshal([]byte(severityGuide), &levels); err != nil {
		t.Fatal(err)
	}
	want := unit.Severities()
	if len(levels) != len(want) {
		t.Fatalf("severity.json defines %d levels, want %v", len(levels), want)
	}
	for _, level := range want {
		entry := levels[level]
		if strings.TrimSpace(entry.Criterion) == "" || len(entry.Examples) == 0 {
			t.Errorf("%s needs a criterion and at least one example", level)
		}
		for _, example := range entry.Examples {
			if strings.TrimSpace(example) == "" {
				t.Errorf("%s contains an empty example", level)
			}
		}
	}
}

func TestGradingStagesReceiveSeverityGuide(t *testing.T) {
	review, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	scan, err := LoadScanDefault()
	if err != nil {
		t.Fatal(err)
	}
	for stage, task := range map[string]*LlmConversation{
		"plan": review.PlanTask, "R1": &review.MainTask,
		"R2": review.HypothesisReviewTask, "scan": &scan.MainTask,
	} {
		var copies int
		for _, msg := range task.Messages {
			if msg.Role == "system" {
				copies += strings.Count(msg.Content, strings.TrimSpace(severityGuide))
			}
		}
		if copies != 1 {
			t.Errorf("%s system prompt contains %d copies of severity.json, want one", stage, copies)
		}
	}
}

func TestLoadDefault_HypothesisReviewVerificationContract(t *testing.T) {
	tpl, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault() error: %v", err)
	}

	system := tpl.HypothesisReviewTask.Messages[0].Content
	for _, required := range []string{
		"## Verification protocol",
		"Verify reachability before consequence",
		"every item in `uncertainty`",
		"CCR does not investigate behavior owned only by an external provider",
		"do not prove that the material entails the conclusion",
		"use `insufficient` rather than guessing",
	} {
		if !strings.Contains(system, required) {
			t.Errorf("Hypothesis Review system prompt is missing %q", required)
		}
	}
}

func TestValidate_PassesOnDefault(t *testing.T) {
	tpl, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault() error: %v", err)
	}
	if err := tpl.Validate(); err != nil {
		t.Errorf("Validate() error: %v", err)
	}
}

func TestApplyLanguage(t *testing.T) {
	tpl, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault() error: %v", err)
	}

	tpl.ApplyLanguage("Chinese")
	suffix := "\n\nAlways respond in Chinese."
	if !strings.HasSuffix(tpl.MainTask.Messages[0].Content, suffix) {
		t.Errorf("MainTask system message does not end with %q", suffix)
	}
	if !strings.HasSuffix(tpl.PlanTask.Messages[0].Content, suffix) {
		t.Errorf("PlanTask system message does not end with %q", suffix)
	}
	if !strings.HasSuffix(tpl.MemoryCompressionTask.Messages[0].Content, suffix) {
		t.Errorf("MemoryCompressionTask system message does not end with %q", suffix)
	}
	if !strings.HasSuffix(tpl.HypothesisReviewTask.Messages[0].Content, suffix) {
		t.Errorf("HypothesisReviewTask system message does not end with %q", suffix)
	}
}

func TestApplyLanguage_DefaultEnglish(t *testing.T) {
	tpl, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault() error: %v", err)
	}

	tpl.ApplyLanguage("")
	suffix := "\n\nAlways respond in English."
	if !strings.HasSuffix(tpl.MainTask.Messages[0].Content, suffix) {
		t.Errorf("MainTask system message does not end with %q", suffix)
	}
}

func TestReasoningEffortSurvivesTaskTemplateResolution(t *testing.T) {
	conv, err := resolveConversation(manifestConversation{ReasoningEffort: "minimal"})
	if err != nil || conv.ReasoningEffort != "minimal" {
		t.Fatalf("conversation=%+v error=%v", conv, err)
	}
	var task LlmConversation
	if err := json.Unmarshal([]byte(`{"reasoning_effort":"max","messages":[]}`), &task); err != nil {
		t.Fatal(err)
	}
	if task.ReasoningEffort != "max" {
		t.Fatalf("effort=%q", task.ReasoningEffort)
	}
}
