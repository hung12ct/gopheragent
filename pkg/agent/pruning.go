package agent

import (
	"fmt"
	"unicode/utf8"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// softTrimThreshold is the max rune length of a tool result before it gets pruned.
const softTrimThreshold = 4000

// retentionHead is the number of runes to keep from the start of a pruned message.
const retentionHead = 1500

// retentionTail is the number of runes to keep from the end of a pruned message.
const retentionTail = 1500

// outlierTrimThreshold is the max rune length before an entire message is discarded.
// (~50k chars is around 12k tokens, often indicating memory leaks or raw database dumps).
const outlierTrimThreshold = 50000

// toolArgTruncateLen is the rune length kept by truncateToolArguments when a
// tool result is force-truncated as a last-resort token-budget defense.
const toolArgTruncateLen = 500

// toolArgTruncateSuffix marks a clipped tool result. ASCII, so its byte
// length is its rune length.
const toolArgTruncateSuffix = "\n... (output truncated by system to save tokens)"

// runeSlice returns s[start:end] measured in runes, safe for multi-byte UTF-8.
// Returns "" when the range is empty, inverted, or entirely out of bounds.
// When end exceeds the rune count the slice is clamped to the string's end.
func runeSlice(s string, start, end int) string {
	if end <= start || start < 0 {
		return ""
	}
	var byteStart, byteEnd int
	startFound := false
	runeIdx := 0
	for i := range s {
		if runeIdx == start {
			byteStart = i
			startFound = true
		}
		if runeIdx == end {
			byteEnd = i
			return s[byteStart:byteEnd]
		}
		runeIdx++
	}
	if !startFound {
		return ""
	}
	return s[byteStart:]
}

// pruneContextMessages acts as Layer 1 Defense.
// It performs a soft trim by cutting the middle of excessively long tool responses
// but strictly protects the last 'protectedEnds' messages from any modification.
// All slicing is rune-safe to avoid corrupting multi-byte UTF-8 (CJK, emoji).
//
// The second return value records every message this call rewrote, in
// index order, so enforceTokenBudget can turn the decision into a
// ContextTraceEvent. It is nil when nothing was trimmed — the function
// stays pure and allocates no trace on the healthy path.
func pruneContextMessages(msgs []history.Message, protectedEnds int) ([]history.Message, []ContextRef) {
	if len(msgs) == 0 {
		return msgs, nil
	}

	result := make([]history.Message, 0, len(msgs))
	var changes []ContextRef

	protectStartIdx := max(len(msgs)-protectedEnds, 0)

	for i, msg := range msgs {
		if (msg.Role == "tool" || msg.Role == "assistant") && i < protectStartIdx {
			runeLen := utf8.RuneCountInString(msg.Content)
			estBefore := len(msg.Content) / 4

			if runeLen > outlierTrimThreshold {
				msg.Content = fmt.Sprintf("\n[System: Outlier Payload Truncated] The tool returned %d characters which exceeds the safety threshold of %d. Payload was completely discarded to avoid context explosion. Retry with tighter parameters.\n", runeLen, outlierTrimThreshold)
				changes = append(changes, contextRefFor(i, msg, ContextChangeOutlierDiscarded, estBefore, len(msg.Content)/4))
				result = append(result, msg)
				continue
			}

			if runeLen > softTrimThreshold {
				head := runeSlice(msg.Content, 0, retentionHead)
				tail := runeSlice(msg.Content, runeLen-retentionTail, runeLen)
				omitted := runeLen - retentionHead - retentionTail

				msg.Content = fmt.Sprintf("%s\n\n... [%d chars truncated] ...\n\n%s", head, omitted, tail)
				changes = append(changes, contextRefFor(i, msg, ContextChangeSoftTrim, estBefore, len(msg.Content)/4))
			}
		}
		result = append(result, msg)
	}

	return result, changes
}

// needsToolRepair reports whether msgs breaks tool_use/tool_result pairing:
// an assistant tool_call with no reply before the next user or assistant
// turn, or a tool message that answers no open call (no assistant turn
// opened it, its ID is not one of that turn's calls, or the call was
// already answered). Read-only and allocation-free, so the per-turn call
// stays free in the healthy case; tool turns are small, so the linear
// scans beat building a set.
func needsToolRepair(msgs []history.Message) bool {
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == "tool" {
			return true
		}
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		end := toolBlockEnd(msgs, i+1)
		block := msgs[i+1 : end]
		for k, r := range block {
			if r.Role == "tool" && !answersOpenCall(m.ToolCalls, block[:k], r.ToolCallID) {
				return true
			}
		}
		for _, tc := range m.ToolCalls {
			if !answered(block, tc.ID) {
				return true
			}
		}
		i = end - 1
	}
	return false
}

// toolBlockEnd returns the index of the next user or assistant message at
// or after j: the end of the block that answers the preceding tool calls.
func toolBlockEnd(msgs []history.Message, j int) int {
	for j < len(msgs) && msgs[j].Role != "user" && msgs[j].Role != "assistant" {
		j++
	}
	return j
}

// answersOpenCall reports whether a tool message with id answers one of
// calls that no message in earlier has answered yet.
func answersOpenCall(calls []history.ToolCall, earlier []history.Message, id string) bool {
	if id == "" || answered(earlier, id) {
		return false
	}
	for _, tc := range calls {
		if tc.ID == id {
			return true
		}
	}
	return false
}

func answered(block []history.Message, id string) bool {
	for _, r := range block {
		if r.Role == "tool" && r.ToolCallID == id {
			return true
		}
	}
	return false
}

// PatchDanglingToolCalls repairs tool_use/tool_result pairing so providers
// accept the history: every tool_call that never received a reply gets a
// synthetic error result, and every tool message that answers no open call
// (a stray or duplicate result) is turned into user text, since Anthropic
// and OpenAI reject such a message on this request and every later one.
// Adopters slicing session history for ad-hoc LLM calls (titling,
// summarisation, classification flows) can apply this before the call.
//
// The same routine runs automatically inside the ReAct loop and provider
// converters — exporting it lets downstream callers that build their own
// message slices stay safe without duplicating the logic.
//
// Returns the input slice unchanged when nothing needs repair (no
// allocation). Synthetic results follow the turn's existing results, in
// tool_calls order; converted strays follow those, so the tool messages
// stay contiguous after their assistant turn.
func PatchDanglingToolCalls(msgs []history.Message) []history.Message {
	return patchDanglingToolCalls(msgs)
}

// patchDanglingToolCalls is PatchDanglingToolCalls; the loop calls it on
// every turn, so the healthy path must stay a read-only scan.
func patchDanglingToolCalls(msgs []history.Message) []history.Message {
	if len(msgs) == 0 || !needsToolRepair(msgs) {
		return msgs
	}
	patched := make([]history.Message, 0, len(msgs)+4)
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == "tool" {
			patched = append(patched, strayToolResult(m))
			continue
		}
		patched = append(patched, m)
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		end := toolBlockEnd(msgs, i+1)
		block := msgs[i+1 : end]
		var strays []history.Message
		for k, r := range block {
			if r.Role == "tool" && !answersOpenCall(m.ToolCalls, block[:k], r.ToolCallID) {
				strays = append(strays, strayToolResult(r))
				continue
			}
			patched = append(patched, r)
		}
		for _, tc := range m.ToolCalls {
			if !answered(block, tc.ID) {
				patched = append(patched, history.Message{
					Role:       "tool",
					Content:    "[System] Tool call interrupted before its result was recorded: result unknown; the call may have run — verify before repeating it.",
					ToolCallID: tc.ID,
					IsError:    true,
				})
			}
		}
		patched = append(patched, strays...)
		i = end - 1
	}
	return patched
}

// strayToolResult keeps a tool message that answers no open call as user
// text, so its content still reaches the model without breaking pairing.
func strayToolResult(r history.Message) history.Message {
	r.Content = fmt.Sprintf("[System] Result for tool call %q, which has no open call to answer:\n%s", r.ToolCallID, r.Content)
	r.Role, r.ToolCallID, r.IsError = "user", "", false
	return r
}

// truncateToolArguments forcefully truncates tool outputs to prevent context
// window overflow when running tight on token budget. Non-tool messages pass
// through unchanged, and so do the last protectedEnds messages. Truncation
// is rune-safe.
//
// Like pruneContextMessages, the second return value names the messages
// this call clipped and is nil when none were.
func truncateToolArguments(msgs []history.Message, protectedEnds int) ([]history.Message, []ContextRef) {
	if len(msgs) == 0 {
		return msgs, nil
	}
	result := make([]history.Message, 0, len(msgs))
	var changes []ContextRef
	protectStart := len(msgs) - protectedEnds
	for i, msg := range msgs {
		if msg.Role == "tool" && i < protectStart && utf8.RuneCountInString(msg.Content) > toolArgTruncateLen {
			// The marker counts toward the limit, and a clip that does not
			// shrink the bytes sent is no truncation at all.
			clipped := runeSlice(msg.Content, 0, toolArgTruncateLen-len(toolArgTruncateSuffix)) + toolArgTruncateSuffix
			if len(clipped) < len(msg.Content) {
				estBefore := len(msg.Content) / 4
				msg.Content = clipped
				changes = append(changes, contextRefFor(i, msg, ContextChangeArgsTruncated, estBefore, len(msg.Content)/4))
			}
		}
		result = append(result, msg)
	}
	return result, changes
}
