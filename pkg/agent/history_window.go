package agent

import "github.com/hung12ct/gopheragent/pkg/history"

// requestPolicy is the configuration deriveRequestMessages reads. Keeping it
// a value lets the request invariant re-run the derivation with exactly the
// settings the loop used.
type requestPolicy struct {
	tokenBudget   int
	historyWindow int
}

// requestPolicy reports the budget left for messages: the tool definitions
// ride on every request (the full registry, an upper bound when a
// ToolSelector narrows it), so their size comes off MaxTokenBudget. A
// floor of 1 keeps an oversized registry from disabling the budget.
func (al *AgentLoop) requestPolicy() requestPolicy {
	budget := al.MaxTokenBudget
	if budget > 0 {
		budget = max(budget-al.toolTokens.tokens(al.Tools), 1)
	}
	return requestPolicy{tokenBudget: budget, historyWindow: al.historyWindow()}
}

// windowCut is where the history window cuts stored history. The request
// keeps the leading system block, then the standing instructions of the
// dropped range (stored[carried[i]], see standingSystem), then
// stored[turn] when the cut falls inside a turn, then stored[start:].
// start == sys means nothing is dropped.
type windowCut struct {
	start   int   // first kept message after the head (and the spliced turn)
	sys     int   // length of the leading system block, always kept
	turn    int   // the spliced user message opening the cut turn, -1 for none
	carried []int // standing instructions kept from stored[sys:start], ascending
}

// dropped counts the messages the request leaves out.
func (c windowCut) dropped() int {
	n := c.start - c.sys - len(c.carried)
	if c.turn >= 0 {
		n--
	}
	return n
}

// historyWindowCut decides where the window cuts stored, keeping the
// standing instructions of the range it drops.
func historyWindowCut(stored []history.Message, window int) windowCut {
	c := windowCutAt(stored, window)
	if c.start > c.sys {
		c.carried = standingSystem(stored[c.sys:c.start])
		for i := range c.carried {
			c.carried[i] += c.sys
		}
	}
	return c
}

// windowCutAt decides where the window cuts stored.
//
// The cut moves in steps of window/2 rather than one message per turn, so
// the request prefix stays byte-identical for many turns and provider
// prompt caches keep hitting; a sliding window would invalidate the cache
// on every call.
//
// The cut then snaps back to the user message opening its turn, so the
// request never opens mid-turn. When keeping that whole turn would exceed
// the window (an agent's own tool loop is one long turn), it snaps back
// instead to the nearest round start — an assistant message right after a
// tool result, so no call loses its result — and the turn's user message
// is spliced in after the system block, so the request still opens with
// the task. Window stays a soft cap by at most one round. When no user
// message lies in range the window drops nothing.
func windowCutAt(stored []history.Message, window int) windowCut {
	sys := leadingSystem(stored)
	none := windowCut{start: sys, sys: sys, turn: -1}
	if window <= 0 || len(stored)-sys <= window {
		return none
	}
	step := max(window/2, 1)
	excess := len(stored) - sys - window
	cut := sys + (excess+step-1)/step*step
	u := cut
	for u >= sys && stored[u].Role != "user" {
		u--
	}
	if u < sys {
		return none
	}
	if len(stored)-u > window {
		for r := cut; r > u+1; r-- {
			if stored[r].Role == "assistant" && stored[r-1].Role == "tool" {
				return windowCut{start: r, sys: sys, turn: u}
			}
		}
	}
	if u == sys {
		return none
	}
	return windowCut{start: u, sys: sys, turn: -1}
}

// applyHistoryWindow returns the request c describes. It never writes
// through to stored: with no system block and no splice it reslices,
// otherwise it copies into a fresh slice.
func applyHistoryWindow(stored []history.Message, c windowCut) []history.Message {
	if c.start == c.sys {
		return stored
	}
	if c.sys == 0 && c.turn < 0 && c.carried == nil {
		return stored[c.start:]
	}
	out := make([]history.Message, 0, len(stored)-c.dropped())
	out = append(out, stored[:c.sys]...)
	for _, i := range c.carried {
		out = append(out, stored[i])
	}
	if c.turn >= 0 {
		out = append(out, stored[c.turn])
	}
	return append(out, stored[c.start:]...)
}

// rebaseRefs maps ContextRef indexes computed on the windowed view back to
// positions in stored history, so a trace stays joinable to Sessions.History.
func rebaseRefs(refs []ContextRef, v requestView, c windowCut) {
	for i := range refs {
		idx := refs[i].Index
		kept := c.sys + len(c.carried)
		switch {
		case idx < c.sys:
		case idx < kept:
			idx = c.carried[idx-c.sys]
		case c.turn >= 0 && idx == kept:
			idx = c.turn
		default:
			idx += c.dropped()
		}
		refs[i].Index = v.storedIndex(idx)
	}
}
