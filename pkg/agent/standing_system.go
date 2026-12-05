package agent

import (
	"slices"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// maxStandingSystem caps the standing instructions one request carries
// from history it otherwise leaves out.
const maxStandingSystem = 8

// A system message stored in the middle of a conversation (an operator
// note, a mode switch) is a standing instruction: it holds until something
// replaces it, as the provider APIs treat system text. When the history
// window or a compaction leaves its turn out of the request, the message is
// kept, verbatim, in the request's system head rather than dropped or
// folded into a summary framed as "not instructions". Information that is
// true only at one moment belongs in WithDynamicContext, which is injected
// per call and never stored.
//
// standingSystem returns the indexes in msgs of the newest
// maxStandingSystem system messages with distinct content, ascending.
// Compaction records are not instructions and are skipped. It returns nil,
// without allocating, when msgs holds none.
func standingSystem(msgs []history.Message) []int {
	if !slices.ContainsFunc(msgs, isStandingSystem) {
		return nil
	}
	var idx []int
	var seen []string // at most maxStandingSystem entries: a scan beats a map
	for i := len(msgs) - 1; i >= 0 && len(idx) < maxStandingSystem; i-- {
		if isStandingSystem(msgs[i]) && !slices.Contains(seen, msgs[i].Content) {
			seen = append(seen, msgs[i].Content)
			idx = append(idx, i)
		}
	}
	slices.Reverse(idx)
	return idx
}

func isStandingSystem(m history.Message) bool {
	return m.Role == "system" && m.Compaction == nil
}
