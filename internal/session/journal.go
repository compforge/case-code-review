// Package session owns CCR v2 evidence and typed checkpoints for embedded PiG
// loops. The journal records calls, never runner decisions or business results.
package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/compforge/go-stdx/uuid"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
	"github.com/qiankunli/case-code-review/internal/transcript/codec"
)

const (
	RunStart   = "run_start"
	Checkpoint = "checkpoint"
)

type Ref struct {
	SessionID   string `json:"session_id"`
	RunID       string `json:"run_id"`
	ExecutionID string `json:"execution_id"`
	Attempt     int    `json:"attempt"`
}
type Record struct {
	Type      string          `json:"type"`
	SessionID string          `json:"session_id"`
	RunID     string          `json:"run_id,omitempty"`
	Seq       uint64          `json:"seq"`
	Timestamp time.Time       `json:"timestamp"`
	Execution *chat.Execution `json:"execution,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

type EventData struct {
	ModelCall      *chat.ModelCallSettings  `json:"model_call,omitempty"`
	ModelAttempt   *chat.ModelAttempt       `json:"model_attempt,omitempty"`
	ModelRequest   *chat.LLMRequest         `json:"model_request,omitempty"`
	LengthRecovery *chat.LengthRecoveryInfo `json:"length_recovery,omitempty"`
	Message        json.RawMessage          `json:"message,omitempty"`
	PartialMessage json.RawMessage          `json:"partial_message,omitempty"`
	Tool           string                   `json:"tool,omitempty"`
	ToolID         string                   `json:"tool_id,omitempty"`
	Args           json.RawMessage          `json:"args,omitempty"`
	ToolResult     *chat.ToolResult         `json:"tool_result,omitempty"`
	IsError        bool                     `json:"is_error,omitempty"`
	Error          string                   `json:"error,omitempty"`
	MessageCosts   []chat.MessageCost       `json:"message_costs,omitempty"`
	ContextItems   []chat.ContextItem       `json:"context_items,omitempty"`
	Compaction     *chat.CompactionInfo     `json:"compaction,omitempty"`
	Summary        *chat.RunSummary         `json:"summary,omitempty"`
	TurnIndex      int                      `json:"turn_index,omitempty"`
}

type Prefix struct {
	SessionID     string
	TruncatedTail bool
	seq           uint64
	offset        int64
}

// +spec=`A torn trailing line is an evidence gap. A corrupt complete record or mixed session is an error.`
func Read(r io.Reader, visit func(Record) error) (Prefix, error) {
	reader := bufio.NewReader(r)
	var p Prefix
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			if p.seq == 0 {
				return p, errors.New("missing CCR session v2 header")
			}
			p.TruncatedTail = len(line) > 0
			return p, nil
		}
		if err != nil {
			return p, err
		}
		var rec Record
		if err = json.Unmarshal(line, &rec); err != nil {
			return p, fmt.Errorf("session record %d: %w", p.seq+1, err)
		}
		if p.seq == 0 {
			var header struct{ Version int }
			if rec.Type != "session_start" || rec.SessionID == "" || json.Unmarshal(rec.Data, &header) != nil || header.Version != 2 {
				return p, errors.New("expected CCR session v2")
			}
			p.SessionID = rec.SessionID
		}
		if rec.SessionID != p.SessionID || rec.Seq != p.seq+1 || rec.Type == "" {
			return p, fmt.Errorf("invalid session record %d", p.seq+1)
		}
		if err = visit(rec); err != nil {
			return p, err
		}
		p.seq = rec.Seq
		p.offset += int64(len(line))
	}
}

type Session struct {
	mu         sync.Mutex
	file       *os.File
	codec      codec.Codec
	id         string
	seq        uint64
	active     *Run
	checkpoint json.RawMessage
	failure    error
}
type Run struct {
	s  *Session
	id string
}

func (s *Session) ID() string           { return s.id }
func (r *Run) ID() string               { return r.id }
func (r *Run) Ref(e chat.Execution) Ref { return Ref{r.s.id, r.id, e.ID, e.Attempt} }
func Create(path string, c codec.Codec) (*Session, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	s := &Session{id: uuid.V4(), file: f, codec: c}
	if err = s.write(Record{Type: "session_start", Data: json.RawMessage(`{"version":2}`)}); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}
func Open(path string, c codec.Codec) (*Session, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	s := &Session{file: f, codec: c}
	p, err := Read(f, func(rec Record) error {
		if rec.Type == Checkpoint {
			s.checkpoint = rec.Data
		}
		return nil
	})
	if err == nil && p.TruncatedTail {
		err = f.Truncate(p.offset)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	s.id, s.seq = p.SessionID, p.seq
	return s, nil
}
func (s *Session) write(rec Record) error {
	if s.failure != nil {
		return s.failure
	}
	rec.SessionID = s.id
	rec.Seq = s.seq + 1
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now()
	}
	if s.active != nil {
		rec.RunID = s.active.id
	}
	s.failure = json.NewEncoder(s.file).Encode(rec)
	if s.failure == nil {
		s.seq++
	}
	return s.failure
}
func (s *Session) BeginRun() (*Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		return nil, errors.New("session already running")
	}
	s.active = &Run{s, uuid.V4()}
	if err := s.write(Record{Type: RunStart}); err != nil {
		s.active = nil
		return nil, err
	}
	return s.active, nil
}
func (s *Session) Close() error { return s.file.Close() }
func (r *Run) append(rec Record) error {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != r {
		return errors.New("session run already closed")
	}
	err := s.write(rec)
	if rec.Type == "run_close" {
		s.active = nil
	}
	if err == nil && rec.Type == Checkpoint {
		s.checkpoint = rec.Data
	}
	return err
}
func (r *Run) Close() error { return r.append(Record{Type: "run_close"}) }
func (r *Run) SaveCheckpoint(v chat.AgentSnapshot) error {
	raw, err := r.s.codec.Marshal(v)
	if err != nil {
		return err
	}
	return r.append(Record{Type: Checkpoint, Data: raw})
}
func (s *Session) LoadCheckpoint() (v chat.AgentSnapshot, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.checkpoint) == 0 {
		return v, false, nil
	}
	err = s.codec.Unmarshal(s.checkpoint, &v)
	return v, err == nil, err
}
func (r *Run) Record(e chat.Event) error {
	switch e.Type {
	case chat.EventToolQueued, chat.EventToolInvokeStart, chat.EventToolInvokeEnd, chat.EventContextPrepareStart, chat.EventContextPrepareEnd:
		return nil
	}
	data := EventData{ModelCall: e.ModelCall, ModelRequest: e.ModelRequest, ModelAttempt: e.ModelAttempt, Tool: e.Tool, ToolID: e.ToolID, Args: e.Args, ToolResult: e.ToolResult, IsError: e.IsError, Compaction: e.Compaction, ContextItems: e.ContextItems, MessageCosts: e.MessageCosts, LengthRecovery: e.LengthRecovery, Summary: e.Summary, TurnIndex: e.TurnIndex}
	if e.Err != nil {
		data.Error = e.Err.Error()
	}
	if e.Message != nil && (e.Type == chat.EventModelExecEnd || e.Type == chat.EventMessageEnd) {
		raw, err := r.s.codec.Marshal(e.Message)
		if err != nil {
			return err
		}
		if e.Err != nil {
			data.PartialMessage = raw
		} else {
			data.Message = raw
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return r.append(Record{Type: string(e.Type), Execution: e.Execution, Timestamp: e.Timestamp, Data: raw})
}
