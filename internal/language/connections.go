package language

import cg "github.com/compforge/codegraph"

// Connection records the source evidence behind a review grouping decision.
// +link=component://docs/unit-model.md
type Connection struct {
	Snapshot   string          `json:"snapshot"`
	Source     string          `json:"source"`
	Target     string          `json:"target"`
	SourcePath string          `json:"source_path,omitempty"`
	TargetPath string          `json:"target_path,omitempty"`
	Kind       cg.RelationKind `json:"kind"`
	Confidence cg.Confidence   `json:"confidence"`
	Touched    bool            `json:"touched"`
}
