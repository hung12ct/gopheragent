package anthropic

import (
	"encoding/json"
	"fmt"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
)

// requestBuilder converts history into the Messages API's system blocks and
// message list.
type requestBuilder struct {
	system   []anthropic.TextBlockParam
	messages []anthropic.MessageParam
}

// buildRequest converts memory, which must already have its dangling tool
// calls patched, into the request's system blocks and messages.
func buildRequest(memory []history.Message) (requestBuilder, error) {
	b := requestBuilder{messages: make([]anthropic.MessageParam, 0, len(memory))}
	for i := range memory {
		if err := b.add(&memory[i]); err != nil {
			return requestBuilder{}, err
		}
	}
	return b, nil
}

func (b *requestBuilder) add(m *history.Message) error {
	// Only user messages render media. Parts on any other role are rejected
	// rather than dropped: the other branches read Content alone, so passing
	// them through would answer from media the model never received.
	if len(m.Parts) > 0 && m.Role != "user" {
		return fmt.Errorf("anthropic: %w: %s message carries %d media parts, which this API accepts only on user messages",
			agent.ErrUnrenderablePart, m.Role, len(m.Parts))
	}
	switch m.Role {
	case "system":
		block := anthropic.TextBlockParam{Text: m.Content}
		if m.CacheHint {
			block.CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		b.system = append(b.system, block)
	case "user":
		return b.addUser(m)
	case "assistant":
		return b.addAssistant(m)
	case "tool":
		b.push(anthropic.MessageParamRoleUser, m.CacheHint, anthropic.NewToolResultBlock(m.ToolCallID, m.Content, m.IsError))
	}
	return nil
}

func (b *requestBuilder) addUser(m *history.Message) error {
	if len(m.Parts) == 0 {
		b.push(anthropic.MessageParamRoleUser, m.CacheHint, anthropic.NewTextBlock(m.Content))
		return nil
	}
	blocks, err := blocksFromMediaParts(m.Content, m.Parts)
	if err != nil {
		return err
	}
	b.push(anthropic.MessageParamRoleUser, m.CacheHint, blocks...)
	return nil
}

func (b *requestBuilder) addAssistant(m *history.Message) error {
	if len(m.ToolCalls) == 0 {
		b.push(anthropic.MessageParamRoleAssistant, m.CacheHint, anthropic.NewTextBlock(m.Content))
		return nil
	}
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.ToolCalls)+1)
	if m.Content != "" {
		blocks = append(blocks, anthropic.NewTextBlock(m.Content))
	}
	for _, tc := range m.ToolCalls {
		var input map[string]any
		if err := json.Unmarshal([]byte(tc.Arguments), &input); err != nil {
			return fmt.Errorf("anthropic: corrupt tool call args for %s: %w", tc.Name, err)
		}
		blocks = append(blocks, anthropic.ContentBlockParamUnion{
			OfToolUse: &anthropic.ToolUseBlockParam{ID: tc.ID, Name: tc.Name, Input: input},
		})
	}
	b.push(anthropic.MessageParamRoleAssistant, m.CacheHint, blocks...)
	return nil
}

// push appends one history message's blocks as a new message, stamping a
// cache breakpoint on its last block when cache is set.
func (b *requestBuilder) push(role anthropic.MessageParamRole, cache bool, blocks ...anthropic.ContentBlockParamUnion) {
	if cache && len(blocks) > 0 {
		stampCacheControl(&blocks[len(blocks)-1])
	}
	b.messages = append(b.messages, anthropic.MessageParam{Role: role, Content: blocks})
}
