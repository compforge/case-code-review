package llm

import (
	"errors"
	"fmt"
	"strings"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

var ErrOutputTruncated = errors.New("model output reached the token limit")

// CompleteText is CCR's completion policy for tasks requiring a whole visible answer.
func CompleteText(response *chat.LLMResponse) (string, error) {
	if response == nil {
		return "", fmt.Errorf("model returned no response")
	}
	if response.Message.StopReason == chat.StopReasonLength {
		return "", ErrOutputTruncated
	}
	text := strings.TrimSpace(stripThinkTags(response.Message.TextContent()))
	if text == "" {
		return "", fmt.Errorf("model returned no visible text")
	}
	return text, nil
}
