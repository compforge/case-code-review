package session

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// +case=`The viewer keeps a pending model request across a torn final line. It must not infer success or share the response of another attempt.`
func TestV2SessionEvidence(t *testing.T) {
	c, err := chat.NewCodec()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "calls.jsonl")
	s, err := Create(path, c)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.BeginRun()
	if err != nil {
		t.Fatal(err)
	}
	req := &chat.LLMRequest{Messages: []chat.Message{chat.UserMsg("read")}, Config: &chat.CallConfig{APIKey: "never-record-this"}}
	for i := 1; i <= 2; i++ {
		id := chat.Execution{ID: "call", Kind: chat.ExecutionKindModel, Attempt: i}
		for _, e := range []chat.Event{{Type: chat.EventModelExecStart, Execution: &id}, {Type: chat.EventModelRequest, Execution: &id, ModelRequest: req}} {
			if err := r.Record(e); err != nil {
				t.Fatal(err)
			}
		}
		if i == 1 {
			msg := chat.Message{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.TextBlock("ok")}, Usage: &chat.Usage{Output: 2}}
			if err := r.Record(chat.Event{Type: chat.EventModelExecEnd, Execution: &id, Message: msg}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("never-record-this")) {
		t.Fatal("persisted provider credential")
	}
	view, err := ReadSessionView(bytes.NewReader(append(data, '{')), c)
	if err != nil || view.Session.Source != "pig" || len(view.Issues) != 2 {
		t.Fatalf("session=%+v err=%v", view, err)
	}
	var statuses []string
	for _, n := range view.Nodes {
		if n.Kind() == "model_call" {
			statuses = append(statuses, n.Base().Status)
		}
	}
	if strings.Join(statuses, ",") != "completed,unknown" {
		t.Fatal(statuses)
	}
	var header Record
	if err := json.Unmarshal(bytes.SplitN(data, []byte("\n"), 2)[0], &header); err != nil {
		t.Fatal(err)
	}
	header.Data = json.RawMessage(`{"version":1}`)
	raw, _ := json.Marshal(header)
	if _, err := ReadSessionView(bytes.NewReader(append(raw, '\n')), c); err == nil {
		t.Fatal("accepted legacy session")
	}
}
