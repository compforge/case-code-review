package formation

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/qiankunli/case-code-review/internal/unit"
	"github.com/qiankunli/case-code-review/internal/unit/change"
)

// +case=One hundred changed functions form eight dense regions separated by seven calls. A ceiling of ten preserves all eight, while seven requires just one contraction.
// +link=component://docs/unit-model.md
func TestReviewCommunityCeiling(t *testing.T) {
	files := map[string]string{"go.mod": "module example\n"}
	var changes []change.Change
	for i := range 100 {
		path := fmt.Sprintf("f%02d.go", i)
		var body strings.Builder
		fmt.Fprintf(&body, "func F%02d(){", i)
		for j := i + 1; j < 100; j++ {
			if j == i+1 || j*8/100 == i*8/100 {
				fmt.Fprintf(&body, "F%02d();", j)
			}
		}
		body.WriteString("}")
		files[path] = "package p\n" + body.String() + "\n"
		changes = append(changes, edit(path, files[path], 2, fmt.Sprintf("func F%02d(){}", i), body.String()))
	}
	analyzer := graphRepo(t, files)
	for _, limit := range []int{10, 7, 0} {
		var report GroupingReport
		us, err := Form(Config{Changes: changes, Analyzer: analyzer, CallChain: true, MaxUnits: limit, OnGrouped: func(r GroupingReport) { report = r }})
		if err != nil {
			t.Fatal(err)
		}
		assertCoverage(t, changes, us)
		if limit == 0 {
			for _, u := range us {
				if len(u.Paths()) > maxGroupFiles {
					t.Fatalf("default file limit lost: %v", u.Paths())
				}
			}
			continue
		}
		if report.LimitExceeded || len(us) != min(limit, 8) {
			t.Fatalf("limit %d, got %d, steps %+v", limit, len(us), report.Steps)
		}
		cuts := map[[2]string]int{}
		for _, u := range us {
			for _, e := range u.Boundaries {
				cuts[[2]string{e.FromFragment, e.ToFragment}]++
			}
			if u.BudgetExceeded || !slices.ContainsFunc(u.Clues, func(c unit.Clue) bool { return strings.Contains(c.Text, "Community entry points") }) {
				t.Fatalf("budget or representative missing for %v", u.Paths())
			}
			if limit == 10 && (len(u.Paths()) < 12 || len(u.Paths()) > 13) {
				t.Fatalf("split region: %v", u.Paths())
			}
		}
		if len(cuts) != len(us)-1 {
			t.Fatalf("unexpected cut edges %v", cuts)
		}
		if limit == 7 && report.Steps[len(report.Steps)-1].Strategy != "community" {
			t.Fatalf("missed quotient: %+v", report.Steps)
		}
	}
}
