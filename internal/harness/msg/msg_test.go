package msg

import (
	"encoding/json"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

func TestWrapCreatesAgentMessages(t *testing.T) {
	wire := []chat.Message{{Role: chat.RoleSystem, Content: []chat.ContentBlock{chat.TextBlock("you are a reviewer")}}, {Role: chat.RoleUser, Content: []chat.ContentBlock{chat.TextBlock("review this")}}, {Role: chat.RoleAssistant, Content: append([]chat.ContentBlock{chat.TextBlock("thinking…")}, chat.ToolCallBlock(chat.ToolCall{ID: "c1", Name: "search_code", Args: json.RawMessage(`{"q":"x"}`)}))}, {Role: chat.RoleTool, Content: []chat.ContentBlock{chat.TextBlock("3 hits")}, Metadata: map[string]any{"tool_call_id": "c1"}}, {Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.TextBlock("done")}}}
	got := Wrap(wire)
	if len(got) != len(wire) {
		t.Fatal("conversion must remain 1:1")
	}
	toolCall, _ := got[2].ToMessage()
	if calls := toolCall.ToolCalls(); len(calls) != 1 || calls[0].Name != "search_code" {
		t.Fatalf("tool call conversion = %#v", calls)
	}
	toolResult, _ := got[3].ToMessage()
	if toolResult.Role != "tool" || toolResult.Metadata["tool_call_id"] != "c1" {
		t.Fatalf("tool result conversion = %#v", toolResult)
	}
}

func TestText(t *testing.T) {
	m, _ := Text("user", "hi").ToMessage()
	if m.Role != "user" || m.TextContent() != "hi" {
		t.Fatalf("Text lowered wrong: %+v", m)
	}
}
