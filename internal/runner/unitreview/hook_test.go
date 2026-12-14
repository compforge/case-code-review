package unitreview

import (
	"context"
	"strings"
	"testing"

	"github.com/qiankunli/case-code-review/internal/harness"
	"github.com/qiankunli/case-code-review/internal/recording"
)

func TestHypothesisHookAnchorsOutputToUnitScope(t *testing.T) {
	var hypotheses []Hypothesis
	hook := &HypothesisHook{OnResolved: func(h Hypothesis) { hypotheses = append(hypotheses, h) }}
	call := harness.ToolRequest{
		Scope: recording.Scope{
			ID: "chain", Kind: "unit", Type: "callchain", Paths: []string{"a.go", "b.go"},
		},
		Tool: SubmitHypothesis,
		Args: map[string]any{
			"path":               "outside.go",
			"content":            "returns stale data",
			"existing_code":      "return cached",
			"trigger":            "the cache entry expires",
			"impact":             "the caller sees stale data",
			"change_attribution": "the diff removed the expiry check",
			"evidence":           []any{"b.go:10"},
			"uncertainty":        "",
			"category":           "bug",
			"severity":           "high",
		},
	}
	checkpoint, handled := hook.HandleTool(context.Background(), call)
	if !handled || checkpoint.Completed || len(hypotheses) != 0 || !strings.Contains(checkpoint.Data, "outside.go") || !strings.Contains(checkpoint.Data, "b.go") {
		t.Fatalf("invalid anchor was accepted or lacked correction: %+v %+v", checkpoint, hypotheses)
	}
	call.Args["path"] = "b.go"
	checkpoint, handled = hook.HandleTool(context.Background(), call)
	if !handled || !checkpoint.Completed || checkpoint.Data != HypothesisSubmitted {
		t.Fatalf("unexpected hook result: handled=%v checkpoint=%+v", handled, checkpoint)
	}
	if len(hypotheses) != 1 || hypotheses[0].Path != "b.go" || hypotheses[0].OriginUnit != "chain" {
		t.Fatalf("hypothesis must stay inside its Unit scope: %+v", hypotheses)
	}
}
