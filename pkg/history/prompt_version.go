package history

import "strings"

// promptVersionPrefix is the marker prepended to a session's stored system
// message when SessionManager.PromptVersion is set. The marker is an HTML
// comment so any LLM that surfaces the system prompt verbatim renders it
// invisibly. Operators querying the storage layer (e.g. SELECT messages
// FROM agent_sessions) can grep for this marker to audit which prompt
// version each session is running.
const promptVersionPrefix = "<!-- prompt-version:"
const promptVersionSuffix = " -->\n"

// stampPromptVersion prepends a prompt-version marker to body. Empty
// version returns body unchanged so this is zero-overhead when the
// feature is unused.
func stampPromptVersion(version, body string) string {
	if version == "" {
		return body
	}
	return promptVersionPrefix + version + promptVersionSuffix + body
}

// withSystemPrompt returns a copy of msgs carrying the current system
// prompt. A leading system message has its Content replaced; a leading
// compaction record is kept intact and the prompt is prepended as a new
// system message, since overwriting it would destroy the summary. An empty
// history (a fork at 0, tasks saved before the first turn) reads as the
// prompt alone, like an unseen session. prepended reports that indices
// shifted, so index-based stores can drop their persisted-count hints.
func withSystemPrompt(msgs []Message, prompt string) (out []Message, prepended bool) {
	if len(msgs) == 0 {
		return []Message{{Role: "system", Content: prompt}}, false
	}
	if msgs[0].Compaction != nil {
		out = make([]Message, 0, len(msgs)+1)
		out = append(out, Message{Role: "system", Content: prompt})
		return append(out, msgs...), true
	}
	out = make([]Message, len(msgs))
	copy(out, msgs)
	if out[0].Role == "system" {
		out[0].Content = prompt
	}
	return out, false
}

// extractPromptVersion peels off any prompt-version marker at the start
// of content and returns (version, remaining). If the content does not
// start with a marker, version is "" and remaining is content unchanged.
// Used by tests / migration tooling that wants to inspect the stored
// version without parsing the full system message body.
func extractPromptVersion(content string) (version, remaining string) {
	rest, ok := strings.CutPrefix(content, promptVersionPrefix)
	if !ok {
		return "", content
	}
	idx := strings.Index(rest, promptVersionSuffix)
	if idx < 0 {
		return "", content
	}
	return rest[:idx], rest[idx+len(promptVersionSuffix):]
}
