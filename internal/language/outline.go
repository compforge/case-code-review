package language

import (
	"fmt"
	"strings"

	cg "github.com/compforge/codegraph"
	"github.com/compforge/repokit/toolkit/go"
)

// FileOutline presents the reviewed version of a file to the model.
type FileOutline struct {
	Path     string
	Language Language
	report   repokit.OutlineReport
	rendered string
}

func (o FileOutline) Empty() bool { return len(o.report.Entries) == 0 && o.rendered == "" }

func (o FileOutline) Render() string {
	if o.rendered != "" {
		return o.rendered
	}
	return o.renderEntries(o.report.Entries)
}

// RenderRange keeps the selected declarations and their owning context.
func (o FileOutline) RenderRange(start, end int) string {
	if o.rendered != "" || start < 1 || end < start {
		return o.Render()
	}
	return o.renderEntries(o.report.EntriesInRange(o.report.Path, start, end))
}

func (o FileOutline) renderEntries(entries []*repokit.OutlineEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "File outline: %s (%s)\n", o.Path, o.Language)
	var write func([]*repokit.OutlineEntry, int)
	write = func(entries []*repokit.OutlineEntry, depth int) {
		for _, entry := range entries {
			label := strings.ToLower(string(entry.Kind))
			if o.Language == "go" {
				switch entry.Kind {
				case cg.Struct, cg.Interface, cg.Type, cg.TypeAlias:
					label = "type"
				}
			}
			header := displaySignature(entry.Signature)
			if header == "" {
				header = entry.Name
			}
			span := locationSpan(entry.Location)
			fmt.Fprintf(&b, "%s- %s %s — L%d", strings.Repeat("  ", depth), label, header, span.Start)
			if span.End > span.Start {
				fmt.Fprintf(&b, "-%d", span.End)
			}
			b.WriteByte('\n')
			write(entry.Children, depth+1)
		}
	}
	write(entries, 0)
	return strings.TrimRight(b.String(), "\n")
}
