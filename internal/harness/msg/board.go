package msg

import (
	chat "github.com/qiankunli/case-code-review/internal/transcript"
)

// Board is Unit Review's digest of peer units' bulletins. Like
// File it is re-derivable — the content came from the board and can be pulled
// again — so its compact form is a reference to fresh notes.
type Board struct {
	messageMeta
	digest         string
	representation boardRepresentation
}

type boardRepresentation uint8

const (
	boardDigest boardRepresentation = iota
	boardReference
)

// NewBoard wraps a rendered board digest as an evictable user message.
func NewBoard(digest string) *Board { return &Board{messageMeta: newMessageMeta(), digest: digest} }

func (b *Board) renderCurrent() chat.Message {
	return b.render(b.representation)
}

func (b *Board) GetRole() chat.Role { return domainRole(b.renderCurrent()) }
func (b *Board) Raw() chat.AgentMessage {
	raw := *b
	raw.representation = boardDigest
	return &raw
}
func (b *Board) TextContent() string     { return domainText(b.renderCurrent()) }
func (b *Board) ThinkingContent() string { return "" }
func (b *Board) HasToolCalls() bool      { return domainHasToolCalls(b.renderCurrent()) }
func (b *Board) ToMessage() (chat.Message, bool) {
	return domainToMessage(b.renderCurrent(), "", b.GetTimestamp())
}

func (b *Board) render(representation boardRepresentation) chat.Message {
	if representation >= boardReference {
		return chat.Message{Role: chat.RoleUser, Content: []chat.ContentBlock{chat.TextBlock("(peer-unit board notes compacted; fresh notes can be pulled again)")}}
	}
	return chat.Message{Role: chat.RoleUser, Content: []chat.ContentBlock{chat.TextBlock(b.digest)}}
}

func (b *Board) Compact(expect float64) (chat.AgentMessage, float64) {
	next := *b
	next.representation, expect = compactRepresentation(expect, b.representation, boardReference, next.render)
	return &next, expect
}

func (b *Board) Priority() int { return 0 }
