package grouping

import (
	cg "github.com/compforge/codegraph"
	"github.com/compforge/repokit/toolkit/go"
)

// fragmentNodes is a grouping-time association, never stored on Fragment.
// Names alone cannot bind two source regions. Matching uses the same version,
// file and declaration span. Unknown edits stay unbound.
func fragmentNodes(f Fragment, declarations map[string][]cg.Node, before bool) []string {
	elements, path := f.After, f.Path
	if before {
		elements, path = f.Before, f.OldPath
	}
	var ids []string
	for _, e := range elements {
		for _, n := range declarations[path] {
			l := n.Location
			if l.StartByte >= e.StartByte && l.EndByte <= e.EndByte && (e.Kind != repokit.ElementImport || n.Kind == cg.Import) {
				// Nested declarations belong to their own fragment when they changed.
				// Bind the matching named declaration rather than every contained node.
				if e.Name != "" && n.QualifiedName != e.Name && n.Name != e.Name {
					continue
				}
				ids = append(ids, n.ID)
			}
		}
	}
	return uniqueIDs(ids)
}

// Index once per snapshot. All elements from a file share the same candidate declarations.
func declarationsByFile(nodes []cg.Node) map[string][]cg.Node {
	byFile := make(map[string][]cg.Node)
	for _, n := range nodes {
		if n.Location != nil && !n.Kind.IsOccurrence() && n.Kind != cg.DocumentNodeKind {
			byFile[n.Location.Path] = append(byFile[n.Location.Path], n)
		}
	}
	return byFile
}
