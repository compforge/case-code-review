package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Pi-in-Go/PiG/ai"
	"github.com/Pi-in-Go/PiG/codemode"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// CodeMode shares compiled WASM across units. Sandbox calls inherit only the
// current execution's read-only grants and never extend its model transcript.
type CodeMode struct {
	sandbox     *codemode.Sandbox
	description string
}

type codeScopeKey struct{}
type codeScope struct {
	mu     sync.Mutex
	run    *piRun
	parent string
	calls  int
	closed bool
}

func NewCodeMode(children []chat.Tool) (*CodeMode, error) {
	var tools []codemode.Tool
	var desc strings.Builder
	desc.WriteString("Run an async JavaScript function body. Use await tools[name](args) and return only the JSON evidence needed.")
	for _, t := range children {
		schema, err := json.Marshal(t.Schema())
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&desc, "\n%q: %s. Arguments: %s", t.Name(), t.Description(), schema)
		tools = append(tools, codemode.Tool{Name: t.Name(), Description: t.Description(), InputSchema: schema, Execute: func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
			scope := ctx.Value(codeScopeKey{}).(*codeScope)
			return scope.execute(ctx, t, args)
		}})
	}
	sandbox, err := codemode.NewSandbox(codemode.SandboxOptions{Tools: tools, MemoryLimitBytes: 16 << 20, TimeoutMs: 30000})
	if err != nil {
		return nil, err
	}
	return &CodeMode{sandbox: sandbox, description: desc.String()}, nil
}

func (c *CodeMode) Name() string        { return "codemode" }
func (c *CodeMode) Description() string { return c.description }
func (c *CodeMode) Schema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"script": map[string]any{"type": "string"}}, "required": []string{"script"}}
}
func (c *CodeMode) Close() error { return c.sandbox.Close() }

func (c *CodeMode) Execute(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var input struct{ Script string }
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, err
	}
	scope, ok := ctx.Value(codeScopeKey{}).(*codeScope)
	if !ok {
		return nil, errors.New("codemode requires an active review execution")
	}
	defer func() {
		scope.mu.Lock()
		scope.closed = true
		scope.mu.Unlock()
	}()
	result, err := c.sandbox.Execute(ctx, input.Script, codemode.ExecuteOptions{})
	if err != nil {
		return nil, err
	}
	const limit = 32 << 10
	if !result.OK {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New(result.Error.Message[:min(limit, len(result.Error.Message))])
	}
	if len(result.Value) > limit {
		return json.Marshal(map[string]any{"truncated": true, "preview": string(result.Value[:limit])})
	}
	return result.Value, nil
}

// +spec=`Child calls are scoped to one script. Only its returned value enters the conversation, so hidden source reads never suppress a later direct read.`
func (s *codeScope) execute(ctx context.Context, t chat.Tool, args json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("codemode execution closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.calls >= 64 {
		return nil, errors.New("codemode tool call limit reached")
	}
	s.calls++
	id := fmt.Sprintf("%s/child-%d", s.parent, s.calls)
	coord := s.run.toolID(id, s.parent)
	call := chat.ToolCall{ID: id, Name: t.Name(), Args: args}
	s.run.startTool(coord, call)
	validated, err := ai.ValidateToolArgumentsSchema(t.Name(), t.Schema(), args)
	var result chat.ToolResult
	if err == nil {
		call.Args = validated
		result, err = s.run.invoke(ctx, t, chat.ToolExecution{Execution: coord, Call: call})
	}
	if err != nil {
		result = toolResult(id, t.Name(), err.Error(), true)
	}
	s.run.endTool(coord, result)
	if err != nil {
		return nil, err
	}
	if !json.Valid(result.Content) {
		return json.Marshal(string(result.Content))
	}
	return result.Content, nil
}
