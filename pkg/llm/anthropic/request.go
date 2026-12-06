package anthropic

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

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
	b.capCacheBreakpoints()
	return b, nil
}

// maxCacheBreakpoints is the API's limit on cache_control blocks per request;
// one more fails the request with a 400.
const maxCacheBreakpoints = 4

// capCacheBreakpoints clears the breakpoints beyond maxCacheBreakpoints, so a
// host that marks every turn it wants cached does not break on the fifth.
// System breakpoints are kept first, then the newest message ones: a cache
// read looks back from each breakpoint, so the newest cover the most.
func (b *requestBuilder) capCacheBreakpoints() {
	budget := maxCacheBreakpoints
	keep := func(cc *anthropic.CacheControlEphemeralParam) {
		if cc == nil || cc.Type == "" {
			return
		}
		if budget > 0 {
			budget--
			return
		}
		*cc = anthropic.CacheControlEphemeralParam{}
	}
	for i := len(b.system) - 1; i >= 0; i-- {
		keep(&b.system[i].CacheControl)
	}
	for i := len(b.messages) - 1; i >= 0; i-- {
		content := b.messages[i].Content
		for j := len(content) - 1; j >= 0; j-- {
			keep(cacheControlOf(&content[j]))
		}
	}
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
		if blank(m.Content) {
			return nil
		}
		if len(b.messages) > 0 {
			// A system message after the conversation started (a soft-landing
			// nudge, a host's mid-run instruction) stays where it is, as user
			// text: hoisting it would move it before the turns it follows and
			// change the system prompt, the head of the prompt-cache prefix,
			// so the call would re-write the whole cache. push puts it after
			// the round's tool_result blocks.
			b.push(anthropic.MessageParamRoleUser, m.CacheHint, anthropic.NewTextBlock("<system>\n"+m.Content+"\n</system>"))
			return nil
		}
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
		b.push(anthropic.MessageParamRoleUser, m.CacheHint, toolResultBlock(m))
	}
	return nil
}

func (b *requestBuilder) addUser(m *history.Message) error {
	if len(m.Parts) == 0 {
		if !blank(m.Content) {
			b.push(anthropic.MessageParamRoleUser, m.CacheHint, anthropic.NewTextBlock(m.Content))
		}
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
	// Thinking blocks lead the turn, as the API returned them.
	blocks := thinkingBlocks(m.ProviderMeta, len(m.ToolCalls)+1)
	if !blank(m.Content) {
		blocks = append(blocks, anthropic.NewTextBlock(m.Content))
	}
	for _, tc := range m.ToolCalls {
		input, err := toolInput(tc.Arguments)
		if err != nil {
			return fmt.Errorf("anthropic: corrupt tool call args for %s: %w", tc.Name, err)
		}
		blocks = append(blocks, anthropic.ContentBlockParamUnion{
			OfToolUse: &anthropic.ToolUseBlockParam{ID: tc.ID, Name: tc.Name, Input: input},
		})
	}
	if !thinkingOnly(blocks) {
		b.push(anthropic.MessageParamRoleAssistant, m.CacheHint, blocks...)
	}
	return nil
}

// thinkingOnly reports whether blocks hold nothing but thinking: such a turn
// has no answer to send, and a message must not end in a thinking block.
func thinkingOnly(blocks []anthropic.ContentBlockParamUnion) bool {
	for i := range blocks {
		if blocks[i].OfThinking == nil && blocks[i].OfRedactedThinking == nil {
			return false
		}
	}
	return true
}

// push adds one history message's blocks, stamping a cache breakpoint on its
// last block when cache is set.
//
// Consecutive messages of one role merge into a single MessageParam: the
// tool results of one assistant turn belong in one user message (sent one
// per message, they teach the model to stop calling tools in parallel). The
// API also wants tool_result blocks ahead of any other block in a user
// message, so a result joining a message that already holds text goes in
// after the leading results rather than at the end.
func (b *requestBuilder) push(role anthropic.MessageParamRole, cache bool, blocks ...anthropic.ContentBlockParamUnion) {
	if len(blocks) == 0 {
		return
	}
	if cache {
		stampCacheControl(&blocks[len(blocks)-1])
	}
	n := len(b.messages)
	if n == 0 || b.messages[n-1].Role != role {
		b.messages = append(b.messages, anthropic.MessageParam{Role: role, Content: blocks})
		return
	}
	prev := &b.messages[n-1]
	if blocks[0].OfToolResult == nil {
		prev.Content = append(prev.Content, blocks...)
		return
	}
	at := 0
	for at < len(prev.Content) && prev.Content[at].OfToolResult != nil {
		at++
	}
	prev.Content = slices.Insert(prev.Content, at, blocks...)
}

// blank reports whether s has no non-whitespace text. The API rejects a text
// block without any, so such text is left out; a message left with no block
// at all is dropped, since an empty content array is rejected too.
func blank(s string) bool {
	return strings.TrimSpace(s) == ""
}

// toolResultBlock renders a tool message. An empty result is sent without
// content rather than as a rejected empty text block.
func toolResultBlock(m *history.Message) anthropic.ContentBlockParamUnion {
	if !blank(m.Content) {
		return anthropic.NewToolResultBlock(m.ToolCallID, m.Content, m.IsError)
	}
	return anthropic.ContentBlockParamUnion{OfToolResult: &anthropic.ToolResultBlockParam{
		ToolUseID: m.ToolCallID,
		IsError:   anthropic.Bool(m.IsError),
	}}
}

// toolInput decodes stored tool-call arguments into the object tool_use
// requires. Empty or whitespace-only arguments (written by some providers
// and older stores for a call without parameters) and JSON null mean no
// arguments; anything else must be a JSON object.
func toolInput(args string) (map[string]any, error) {
	if blank(args) {
		return map[string]any{}, nil
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(args), &input); err != nil {
		return nil, err
	}
	if input == nil {
		input = map[string]any{}
	}
	return input, nil
}
