package memory

import chat "github.com/qiankunli/case-code-review/internal/transcript"

func EstimateTokens(m chat.AgentMessage) int { return chat.EstimateTokens(m) }
func EstimateTotal(ms []chat.AgentMessage) int {
	n := 0
	for _, m := range ms {
		n += EstimateTokens(m)
	}
	return n
}
func EstimateContextTokens(ms []chat.AgentMessage) (usage chat.ContextUsage) {
	for _, m := range ms {
		wire, ok := m.ToMessage()
		if !ok {
			continue
		}
		if u := wire.Usage; u != nil && wire.Role == chat.RoleAssistant && wire.StopReason != chat.StopReasonError && wire.StopReason != chat.StopReasonAborted {
			if input := u.Input + u.CacheRead + u.CacheWrite; input > 0 {
				usage.UsageTokens = input
				usage.TrailingTokens = 0
			}
		}
		usage.TrailingTokens += EstimateTokens(wire)
	}
	usage.Tokens = usage.UsageTokens + usage.TrailingTokens
	return
}
func InvalidateUsage(ms []chat.AgentMessage) []chat.AgentMessage {
	out := append([]chat.AgentMessage(nil), ms...)
	for i, m := range out {
		if wire, ok := m.(chat.Message); ok && wire.Usage != nil {
			wire.Usage = nil
			out[i] = wire
		}
	}
	return out
}
