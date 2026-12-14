package msg

import (
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// Instruction holds a task's identity and constraints. Source evidence belongs
// in separate File/Diff messages so it remains independently compactable.
type Instruction struct{ chat.Message }

func (m Instruction) Raw() chat.AgentMessage                       { return m }
func (m Instruction) FixedContext() chat.AgentMessage              { return m }
func (m Instruction) Compact(float64) (chat.AgentMessage, float64) { return m, 1 }

func FixedText(role, content string) chat.AgentMessage {
	return Instruction{Message: Text(role, content).(chat.Message)}
}

func (Instruction) MaterialKind() string { return "instruction" }
