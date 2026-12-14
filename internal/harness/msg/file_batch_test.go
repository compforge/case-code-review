package msg

import (
	"strings"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/tool"
)

func TestFileBatchKeepsOnePairingAndTypedMembers(t *testing.T) {
	content := tool.EncodeFileReadResults([]string{
		fileResult("a.go", 20, 1, 10, "1|a\n"),
		"Error: file missing.go not found",
		fileResult("b.go", 30, 11, 20, "11|b\n"),
	})
	message := FromLLM(LLMToolResult{
		Tool: FileReadToolName, ToolCallID: "batch-1", Content: content,
	})
	batch, ok := message.(*FileBatch)
	if !ok || len(batch.Files()) != 2 {
		t.Fatalf("batch promotion = %#v", message)
	}
	if batch.Files()[0].Path != "a.go" || batch.Files()[1].Path != "b.go" {
		t.Fatalf("file order = %#v", batch.Files())
	}
	reference, _ := batch.Compact(0)
	items := reference.(*FileBatch).ContextItems()
	if len(items) != 2 || items[0].Identity != "a.go" || items[0].Representation != "reference" || items[1].Identity != "b.go" {
		t.Fatalf("batch context items = %#v", items)
	}
	wire := batch.renderCurrent()
	if wire.Metadata["tool_call_id"] != "batch-1" || !strings.Contains(wire.TextContent(), "missing.go") {
		t.Fatalf("batch lowering lost pairing/error: %+v", wire)
	}
}

func TestDedupFilesHandlesBatchMembers(t *testing.T) {
	older := mkFile(t, "a.go", 20, 1, 10)
	content := tool.EncodeFileReadResults([]string{
		fileResult("a.go", 20, 1, 20, "1|new\n"),
		fileResult("b.go", 20, 1, 20, "1|other\n"),
	})
	batch := FromLLM(LLMToolResult{
		Tool: FileReadToolName, ToolCallID: "batch-1", Content: content,
	}).(*FileBatch)

	projected, got := DedupFiles([]chat.AgentMessage{older, batch})
	if got != 1 || older.Stubbed() || !projected[0].(*File).Stubbed() {
		t.Fatalf("dedup batch members = %d, original stubbed=%t", got, older.Stubbed())
	}
}
