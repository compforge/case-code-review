package msg

import (
	"strings"

	chat "github.com/qiankunli/case-code-review/internal/transcript"

	"github.com/qiankunli/case-code-review/internal/harness/tool"
)

// SearchBatch keeps search_code's one call/result pairing while exposing each
// query as a typed SearchResult for independent compaction and diagnostics.
type SearchBatch struct {
	messageMeta
	items          []searchBatchItem
	toolCallID     string
	sharedSource   string
	representation searchBatchRepresentation
}

type searchBatchRepresentation uint8

const (
	searchBatchFull searchBatchRepresentation = iota
	searchBatchCondensed
	searchBatchReference
)

type searchBatchItem struct {
	result *SearchResult
	raw    string
}

func (b *SearchBatch) FromLLM(result LLMToolResult) bool {
	if result.IsError || result.Tool != CodeSearchToolName {
		return false
	}
	requests, err := tool.ParseCodeSearchRequests(result.Arguments)
	if err != nil {
		return false
	}
	parts, ok := tool.DecodeCodeSearchResults(result.Content)
	if !ok || len(parts) != len(requests) {
		return false
	}
	items := make([]searchBatchItem, len(parts))
	for i, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" || strings.HasPrefix(trimmed, "Error:") ||
			strings.HasPrefix(trimmed, "search_code timed out") {
			items[i].raw = part
			continue
		}
		items[i].result = &SearchResult{
			messageMeta: result.messageMeta(),
			Tool:        CodeSearchToolName,
			Query:       requests[i].SearchText,
			Content:     part,
			NoMatches:   searchHadNoMatches(part),
		}
		if outcome, ok := tool.ParseCodeSearchOutcome(part); ok {
			items[i].result.NoMatches = true
			items[i].result.SearchStatus = outcome.Status
			items[i].result.SearchedFiles = outcome.SearchedFiles
		}
	}
	_, sharedSource := tool.SplitCodeSearchSource(result.Content)
	*b = SearchBatch{sharedSource: sharedSource, messageMeta: result.messageMeta(), items: items, toolCallID: result.ToolCallID}
	return true
}

func (b *SearchBatch) renderCurrent() chat.Message {
	return b.render(b.representation)
}

func (b *SearchBatch) GetRole() chat.Role { return domainRole(b.renderCurrent()) }
func (b *SearchBatch) Raw() chat.AgentMessage {
	raw := b.clone()
	raw.representation = searchBatchFull
	for i := range raw.items {
		if raw.items[i].result != nil {
			raw.items[i].result.representation = searchFull
		}
	}
	return raw
}
func (b *SearchBatch) TextContent() string     { return domainText(b.renderCurrent()) }
func (b *SearchBatch) ThinkingContent() string { return "" }
func (b *SearchBatch) HasToolCalls() bool      { return domainHasToolCalls(b.renderCurrent()) }
func (b *SearchBatch) ToMessage() (chat.Message, bool) {
	return domainToMessage(b.renderCurrent(), b.ToolName(), b.GetTimestamp())
}

func (b *SearchBatch) render(representation searchBatchRepresentation) chat.Message {
	parts := make([]string, len(b.items))
	for i, item := range b.items {
		if item.result != nil {
			parts[i] = item.result.render(searchRepresentation(representation))
		} else {
			parts[i] = item.raw
		}
	}
	content := tool.EncodeCodeSearchResults(parts)
	if representation == searchBatchFull {
		content = tool.AppendCodeSearchSource(content, b.sharedSource)
	}
	return chat.Message{Role: chat.RoleTool, Content: []chat.ContentBlock{chat.TextBlock(content)}, Metadata: map[string]any{"tool_call_id": b.toolCallID}}
}

func (b *SearchBatch) ToolName() string { return CodeSearchToolName }

func (b *SearchBatch) Priority() int { return 0 }

func (b *SearchBatch) Compact(expect float64) (chat.AgentMessage, float64) {
	next := b.clone()
	next.representation, expect = compactRepresentation(expect, b.representation, searchBatchReference, next.render)
	return next, expect
}

// Results returns successful typed members in request order. Item-local
// errors remain in the wire batch but are not evidence-bearing results.
func (b *SearchBatch) Results() []*SearchResult {
	results := make([]*SearchResult, 0, len(b.items))
	for _, item := range b.items {
		if item.result != nil {
			results = append(results, item.result)
		}
	}
	return results
}

func (b *SearchBatch) clone() *SearchBatch {
	copyBatch := &SearchBatch{sharedSource: b.sharedSource, messageMeta: b.messageMeta, toolCallID: b.toolCallID, representation: b.representation, items: make([]searchBatchItem, len(b.items))}
	for i, item := range b.items {
		copyBatch.items[i].raw = item.raw
		if item.result != nil {
			result := *item.result
			result.Paths = append([]string(nil), item.result.Paths...)
			if item.result.SearchedFiles != nil {
				count := *item.result.SearchedFiles
				result.SearchedFiles = &count
			}
			copyBatch.items[i].result = &result
		}
	}
	return copyBatch
}
