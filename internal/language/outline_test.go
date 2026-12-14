package language

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileOutlineUsesGoEnrichmentAndTreeSitterStructure(t *testing.T) {
	tests := []struct {
		path, source string
		want         []string
		reject       []string
	}{
		{
			path: "service.go",
			source: `package service

type Service struct {
	repo Repository
	timeout time.Duration
}

func (s *Service) Run() error { return nil }
`,
			want: []string{"- type type Service struct", "- field repo Repository", "- field timeout time.Duration", "- method func (s *Service) Run() error"},
		},
		{
			path: "Service.java",
			source: `class Service {
  private final String token = "do-not-keep";
  int retries;
  void run() {}
}
`,
			want:   []string{"- class class Service", "- method void run()"},
			reject: []string{"do-not-keep", "- field"},
		},
		{
			path: "service.ts",
			source: `class Service {
  private token: string = "do-not-keep";
  readonly retries: number;
  run(): void {}
}
interface Request { id: string; }
`,
			want:   []string{"- class class Service", "- method run(): void", "- interface interface Request", "- field private token: string", "- property id: string"},
			reject: []string{"do-not-keep"},
		},
		{
			path: "service.py",
			source: `class Service:
    token: str = "do-not-keep"
    retries = 3

    def run(self):
        local = "not-an-attribute"
`,
			want:   []string{"- class class Service:", "  - field token — L2", "  - field retries — L3", "- method def run(self):"},
			reject: []string{"do-not-keep", "not-an-attribute", "local", "- attribute"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			outline, err := NewAnalyzer("").FileOutline(context.Background(), Source{Path: tt.path, Content: tt.source})
			if err != nil {
				t.Fatal(err)
			}
			got := outline.Render()
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("outline missing %q:\n%s", want, got)
				}
			}
			for _, reject := range tt.reject {
				if strings.Contains(got, reject) {
					t.Errorf("outline retained %q:\n%s", reject, got)
				}
			}
		})
	}
}

// +case:id=python_binding_outline,desc=`Annotated, chained and unpacked Python bindings retain names and owners`,expect=`Outline omits initializers while definitions retain full signatures and callable defaults`
func TestPythonOutlineOmitsBindingInitializers(t *testing.T) {
	source := Source{Path: "settings.py", Content: `token: str = "module-value"
first, second = "first-value", "second-value"
left = right = "shared-value"
class Settings:
    enabled: bool = True
    primary, fallback = "primary-value", "fallback-value"
    def run(self, mode="key=value"):
        return mode
`}
	analyzer := NewAnalyzer("")
	outline, err := analyzer.FileOutline(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	got := outline.Render()
	for _, want := range []string{
		"- variable token — L1", "- variable first — L2", "- variable second — L2",
		"- variable left — L3", "- variable right — L3", "- class class Settings:",
		"  - field enabled — L5", "  - field primary — L6", "  - field fallback — L6",
		`  - method def run(self, mode="key=value"):`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("outline missing %q:\n%s", want, got)
		}
	}
	for _, reject := range []string{"module-value", "first-value", "second-value", "shared-value", "True", "primary-value", "fallback-value", "return mode"} {
		if strings.Contains(got, reject) {
			t.Errorf("outline retained %q:\n%s", reject, got)
		}
	}
	analysis, err := analyzer.Analyze(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	for _, definition := range analysis.Definitions {
		if definition.Name == "token" {
			if definition.Signature != "token: str" {
				t.Fatalf("outline policy changed definition signature: %q", definition.Signature)
			}
			return
		}
	}
	t.Fatal("module binding missing from definitions")
}

func TestFileOutlineRangeKeepsOwnerAndIntersectingMembers(t *testing.T) {
	source := Source{Path: "service.go", Content: `package service

type Service struct { repo Repository }

func (s *Service) Run() {}
func helper() {}
`}
	outline, err := NewAnalyzer("").FileOutline(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	got, owners := outline.RangeContext(5, 5)
	if len(owners) != 1 || !strings.Contains(owners[0], "type Service") {
		t.Fatalf("missing owner: %v", owners)
	}
	if !strings.Contains(got, "type Service") || !strings.Contains(got, "Service) Run") || strings.Contains(got, "helper") {
		t.Fatalf("ranged outline off:\n%s", got)
	}
}

func TestGoFileOutlineDoesNotTreatSameNamedFieldAsTypeOwner(t *testing.T) {
	source := Source{Path: "collision.go", Content: `package collision

type Foo struct {
	Bar int
}

type Bar struct{}

func (Bar) Run() {}
`}
	outline, err := NewAnalyzer("").FileOutline(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	got := outline.Render()
	if strings.Count(got, "func (Bar) Run()") != 1 {
		t.Fatalf("method duplicated under same-named field:\n%s", got)
	}
	fooStart := strings.Index(got, "- type type Foo")
	barTypeStart := strings.Index(got, "- type type Bar")
	runStart := strings.Index(got, "  - method func (Bar) Run()")
	if fooStart < 0 || barTypeStart < 0 || runStart < 0 || runStart < barTypeStart || (barTypeStart > fooStart && runStart < barTypeStart) {
		t.Fatalf("method is not nested under type Bar:\n%s", got)
	}
}

func TestJavaFileOutlinePreservesNestedOwners(t *testing.T) {
	source := Source{Path: "Nested.java", Content: `class Outer {
  class Inner {
    int value;
    void run() {}
  }
}
`}
	outline, err := NewAnalyzer("").FileOutline(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	got := outline.Render()
	for _, want := range []string{
		"- class class Outer",
		"  - class class Inner",
		"    - method void run()",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("nested Java outline missing %q:\n%s", want, got)
		}
	}
}

func TestTreeSitterFileOutlinePreservesProviderKinds(t *testing.T) {
	outline, err := NewAnalyzer("").FileOutline(context.Background(), Source{
		Path: "status.ts",
		Content: `enum Status {
  Ready,
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := outline.Render(); !strings.Contains(got, "- enum enum Status — L1-3") {
		t.Fatalf("gotreesitter kind or range missing:\n%s", got)
	}
}

func TestPythonFileOutlineDoesNotRequirePythonRuntime(t *testing.T) {
	t.Setenv("PATH", "")
	outline, err := NewAnalyzer("").FileOutline(context.Background(), Source{
		Path: "service.py",
		Content: `class Service:
    def run(self):
        pass
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := outline.Render()
	if !strings.Contains(got, "- class class Service:") ||
		!strings.Contains(got, "  - method def run(self):") {
		t.Fatalf("gotreesitter Python outline missing:\n%s", got)
	}
}

func TestJSONFileOutlineKeepsKeysAndCompactsLongStrings(t *testing.T) {
	outline, err := NewAnalyzer("").FileOutline(context.Background(), Source{
		Path:    "config.json",
		Content: `{"service":{"name":"long-service-name","enabled":true,"replicas":3},"tag":"x"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := outline.Render()
	for _, want := range []string{`"service"`, `"name": "…"`, `"enabled": "…"`, `"replicas": 3`, `"tag": "x"`} {
		if !strings.Contains(got, want) {
			t.Errorf("JSON outline missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "long-service-name") {
		t.Fatalf("JSON outline retained long value:\n%s", got)
	}
}

func TestMarkdownFileOutlineKeepsHeadingsOnly(t *testing.T) {
	outline, err := NewAnalyzer("").FileOutline(context.Background(), Source{
		Path:    "design.md",
		Content: "preamble secret\n# Design\nlong section secret\n## Flow\nmore details\n```md\n# not a heading\n```\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := outline.Render()
	for _, want := range []string{"# Design", "## Flow", "…"} {
		if !strings.Contains(got, want) {
			t.Errorf("Markdown outline missing %q:\n%s", want, got)
		}
	}
	for _, reject := range []string{"preamble secret", "long section secret", "more details", "not a heading"} {
		if strings.Contains(got, reject) {
			t.Errorf("Markdown outline retained %q:\n%s", reject, got)
		}
	}
}

func TestGraphSignatureKeepsCompositeParameterTypes(t *testing.T) {
	source := Source{Path: "contract.go", Content: "package p\nfunc Work(\n input map[string]struct{ Value int },\n) error { return nil }\n"}
	analyzer := NewAnalyzer("")
	analysis, err := analyzer.Analyze(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := analysis.DefinitionByID("contract.go::Work")
	if !ok || definition.Signature != "func Work( input map[string]struct{ Value int }, ) error" {
		t.Fatal(definition)
	}
	outline, err := analyzer.FileOutline(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if rendered := outline.Render(); !strings.Contains(rendered, definition.Signature) || strings.Contains(rendered, "return nil") {
		t.Fatal(rendered)
	}
}

func TestGraphOutlineRetainsNestedFunctions(t *testing.T) {
	outline, err := NewAnalyzer("").FileOutline(context.Background(), Source{Path: "nested.ts", Content: "function outer() { function inner() {} }"})
	if err != nil {
		t.Fatal(err)
	}
	if got := outline.Render(); !strings.Contains(got, "  - function function inner()") {
		t.Fatal(got)
	}
}

// +case=Range presentation uses the supplied review bytes even when the same path in the checkout holds a different revision.
func TestOutlineUsesReviewedSource(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "service.go"), []byte("package p\ntype CheckoutOnly struct{}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	analyzer := NewAnalyzer(root)
	for _, method := range []string{"Before", "After"} {
		source := Source{Path: "service.go", Content: "package p\ntype Service struct{}\nfunc (Service) " + method + "() {}\nfunc Other() {}"}
		o, err := analyzer.FileOutline(context.Background(), source)
		if err != nil {
			t.Fatal(err)
		}
		got := o.RenderRange(3, 3)
		want := "File outline: service.go (go)\n- type type Service struct — L2\n  - method func (Service) " + method + "() — L3"
		if got != want {
			t.Fatalf("outline for %s:\ngot %s\nwant %s", method, got, want)
		}
	}
}
