package harness

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

func TestExecutionReportsLengthAndPreservesEffortUsage(t *testing.T) {
	zero, one := 0, 1
	for _, limit := range []int{zero, one} {
		response := &chat.LLMResponse{Message: chat.Message{Role: chat.RoleAssistant, Content: []chat.ContentBlock{chat.ThinkingBlock("partial")}, StopReason: chat.StopReasonLength, Usage: &chat.Usage{Input: 4, Output: 32, Reasoning: 32, TotalTokens: 36}}}

		client := &scriptedClient{responses: []*chat.LLMResponse{response, response}}
		result, err := runExecution(t.Context(), ExecutionSpec{ChatModel: client, Messages: []chat.AgentMessage{chat.UserMsg("work")}, NaturalCompletion: true, MaxTurns: 10, MaxLengthRecoveries: &limit, ReasoningEffort: "max"})
		if err != nil || result.State != OutcomeTruncated || result.Reason != "length" {
			t.Fatalf("result=%+v error=%v", result, err)
		}
		requests := client.Requests()
		if len(requests) != limit+1 || result.Usage.Reasoning != 32*(limit+1) || result.Usage.TotalTokens != 36*(limit+1) {
			t.Fatalf("requests=%d usage=%+v", len(requests), result.Usage)
		}
		for _, request := range requests {
			if request.Config.ThinkingLevel != "max" {
				t.Fatalf("effort=%q", request.Config.ThinkingLevel)
			}
		}
	}
}

func TestSummaryLengthFailureIsTruncatedRatherThanLLMError(t *testing.T) {
	execution, err := NewExecution(ExecutionSpec{ChatModel: &scriptedClient{}, Messages: []chat.AgentMessage{chat.UserMsg("work")}})
	if err != nil {
		t.Fatal(err)
	}
	execution.runErr = fmt.Errorf("history summary: %w", chat.ErrOutputTruncated)
	execution.summary = &chat.RunSummary{EndReason: chat.EndReasonError}
	result, err := execution.finish(t.Context())
	if err != nil || result.State != OutcomeTruncated || result.Reason != "length" {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

// +case:id=native_model_passthrough,desc=`the Harness receives native replay state and call settings`,expect=`only lossless tool argument repair changes the response; history and configuration remain intact`
func TestHarnessPreservesNativeHistoryAndCallSettings(t *testing.T) {
	state := &chat.ProviderState{Provider: "test", Model: "model", Data: json.RawMessage(`{"signature":"opaque"}`)}
	thinking := chat.ThinkingBlock("retained reasoning")
	thinking.ProviderState = state
	response := &chat.LLMResponse{Message: chat.Message{Role: chat.RoleAssistant, Content: []chat.ContentBlock{thinking, chat.TextBlock("partial")}, StopReason: chat.StopReasonLength, Usage: &chat.Usage{Input: 4, Output: 9, Reasoning: 7}, Metadata: map[string]any{"route_endpoint": "primary"}}}
	client := &scriptedClient{responses: []*chat.LLMResponse{response}}
	execution, err := NewExecution(ExecutionSpec{ChatModel: client, Messages: []chat.AgentMessage{chat.UserMsg("work")}})
	if err != nil {
		t.Fatal(err)
	}
	executor := chat.NewModelExecutor(chat.ModelExecutorConfig{Middlewares: []chat.ModelMiddleware{execution.recordModel()}})
	messages := []chat.Message{response.Message, chat.UserMsg("continue")}
	config := chat.CallConfig{ThinkingLevel: "xhigh", ThinkingBudget: 128, MaxTokens: 256, PromptCacheKey: "stable-prefix", SessionID: "session", ToolChoice: "none", ResponseFormat: &chat.ResponseFormat{Type: chat.ResponseFormatJSONObject}}
	result, err := executor.Call(t.Context(), client, chat.ModelExecution{Request: chat.LLMRequest{Messages: messages, Config: &config}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Message.Content, response.Message.Content) || !reflect.DeepEqual(result.Message.Usage, response.Message.Usage) {
		t.Fatalf("native response changed: %+v", result)
	}
	request := client.Requests()[0]
	if !reflect.DeepEqual(request.Messages, messages) || !reflect.DeepEqual(request.Config, &config) {
		t.Fatalf("native request changed: %+v", request)
	}
}
