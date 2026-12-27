package history

import "strings"

// The behavior profile is joined to the system prompt between these two
// markers, so code scanning a system message can tell the operator's text
// from the model-written profile.
const (
	behaviorProfileOpen  = "\n\n[USER BEHAVIORAL PROFILE & LONG-TERM MEMORY]: "
	behaviorProfileClose = "\n[END OF USER BEHAVIORAL PROFILE]"
)

// composeSystemPrompt joins the behavior profile (when there is one) to the
// prompt and stamps the prompt version.
func composeSystemPrompt(prompt, version, behavior string) string {
	if behavior != "" {
		// A profile quoting the closing marker must not end its own span.
		// Repeat: one pass can reassemble a marker split by a copy of itself.
		for mark := strings.TrimSpace(behaviorProfileClose); strings.Contains(behavior, mark); {
			behavior = strings.ReplaceAll(behavior, mark, "")
		}
		prompt += behaviorProfileOpen + behavior + behaviorProfileClose
	}
	return stampPromptVersion(version, prompt)
}

// WithoutBehaviorProfile returns a system message's content less the
// behavior profile History joined to it. The profile condenses what the
// user said and may quote any marker, so a scan for markers in the prompt
// must skip it. Content without a profile is returned unchanged.
func WithoutBehaviorProfile(content string) string {
	head, rest, ok := strings.Cut(content, behaviorProfileOpen)
	if !ok {
		return content
	}
	_, tail, ok := strings.Cut(rest, behaviorProfileClose)
	if !ok {
		return content
	}
	return head + tail
}
