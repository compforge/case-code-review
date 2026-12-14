package viewer

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/qiankunli/case-code-review/internal/harness/msg"
	"github.com/qiankunli/case-code-review/internal/recording"
	"github.com/qiankunli/case-code-review/internal/recording/operation"
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

type callSource struct {
	rows []operation.Record
	byID map[operation.ID]operation.Record
}

func readCallSource(path string) (*callSource, error) {
	if _, err := readSessionStart(path); err != nil {
		return nil, err
	}
	transcript, err := recording.ReadJournal(path)
	if err != nil {
		return nil, err
	}
	source := &callSource{rows: transcript.Journal.Operations, byID: transcript.OperationIndex()}
	for _, stage := range source.rows {
		source.byID[stage.ID] = stage
	}
	return source, nil
}

func (s *callSource) sessionFile(stage operation.Record) (string, error) {
	seen := map[operation.ID]bool{}
	for parent := stage; parent.ID != "" && !seen[parent.ID]; parent = s.byID[parent.ParentID] {
		seen[parent.ID] = true
		name, _ := operation.AttributeValue[string](parent.Attributes, "session_file")
		if name == "" {
			continue
		}
		if filepath.Base(name) != name || !strings.HasSuffix(name, ".jsonl") {
			return "", fmt.Errorf("invalid Session filename")
		}
		return name, nil
	}
	return "", nil
}

func (s *callSource) enclosingExecution(call operation.Record) operation.Record {
	seen := map[operation.ID]bool{}
	for parent := call; parent.ID != "" && !seen[parent.ID]; parent = s.byID[parent.ParentID] {
		seen[parent.ID] = true
		if parent.Name == "execution" {
			return parent
		}
	}
	return operation.Record{}
}

// Native failed messages remain inspection evidence even when replay excludes them.
func recordedModelMessage(raw json.RawMessage) (*chat.Message, error) {
	codec, err := msg.Codec()
	if err != nil {
		return nil, err
	}
	var message chat.AgentMessage
	if err := codec.Unmarshal(raw, &message); err != nil {
		return nil, err
	}
	response, ok := message.(chat.Message)
	if !ok {
		response, ok = message.ToMessage()
	}
	if !ok {
		return nil, fmt.Errorf("model response cannot be projected as a message")
	}
	return &response, nil
}
