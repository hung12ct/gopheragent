package agent

import (
	"context"
	"fmt"
	"slices"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// enforceTokenBudget applies the configured MaxTokenBudget by trimming
// tool arguments at the warn threshold and aggressively pruning context
// when the absolute ceiling is exceeded. Returns a derived slice intended
// for the immediate LLM call — callers must NOT persist the result via
// SetHistory or saveSession; the input msgs slice is the source of truth
// for what gets stored. When MaxTokenBudget is zero, falls back to the
// standard PruneContextMessages with default depth.
//
// Every path reports what it rewrote through a ContextTraceEvent —
// including the unbudgeted default path, which used to prune in complete
// silence. The event is suppressed when nothing changed, so a run whose
// context always fits still emits nothing.
func (al *AgentLoop) enforceTokenBudget(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent, iteration int, msgs []history.Message) []history.Message {
	d := deriveRequestMessages(msgs, al.requestPolicy())
	for _, notice := range d.notices {
		al.emit(ctx, sessionKey, streamChan, Event(ThoughtEvent{Message: notice}))
	}
	al.emitContextTrace(ctx, sessionKey, streamChan, iteration, msgs, d)
	return d.messages
}

// contextDerivation is one run of the budget policy over stored history:
// the derived message list plus everything the emitting half needs to
// report what it did.
type contextDerivation struct {
	messages []history.Message
	policy   ContextPolicy
	changes  []ContextRef
	notices  []string

	// windowStart / windowDropped describe the HistoryWindow cut: the
	// stored index the kept conversation starts at, and how many messages
	// before it were left out. windowDropped is 0 when nothing was cut.
	windowStart   int
	windowDropped int

	// summaryIndex is the stored index of the compaction record applied,
	// -1 when the request carries no summary. A record can sit at 0 once
	// a store trims history from the front.
	summaryIndex int
}

// deriveRequestMessages turns stored history into the message list a single
// LLM call should carry. It is the pure half of enforceTokenBudget: same
// input, same output, no emit, no receiver state. Purity is what lets the
// request invariant re-run it as an independent check — see
// AgentLoop.checkRequestInvariant.
//
// The newest compaction record applies first (its summary joins the
// system prompt, the messages it covers leave the request), then the
// history window, so the budget passes only see — and only pay for — the
// turns that will actually be sent. ContextRef indexes are mapped back
// onto stored history afterwards.
func deriveRequestMessages(stored []history.Message, p requestPolicy) contextDerivation {
	v := compactedView(stored)
	c := historyWindowCut(v.msgs, p.historyWindow)
	d := applyTokenBudget(applyHistoryWindow(v.msgs, c), p.tokenBudget)
	rebaseRefs(d.changes, v, c)
	if c.start > c.sys {
		d.windowStart, d.windowDropped = v.storedIndex(c.start), c.dropped()
	}
	d.summaryIndex = v.record
	return d
}

// applyTokenBudget runs the depth prune, plus argument truncation and the
// emergency prune when maxTokenBudget is set and the estimate crosses it.
//
// The passes compound: past the warn ratio tool results are truncated, and
// if the request is still over the budget the emergency prune runs on what
// is left, with one notice for whichever pass ran last. The trailing run of
// tool results (the current round, which the model is about to read) is
// spared by truncation and by the routine depth prune; only the emergency
// prune may soft-trim it.
func applyTokenBudget(stored []history.Message, maxTokenBudget int) contextDerivation {
	current := len(stored) - trailingToolStart(stored)
	depth := max(defaultProtectedEnds, current)
	if maxTokenBudget <= 0 {
		pruned, changes := pruneContextMessages(stored, depth)
		return contextDerivation{messages: pruned, policy: ContextPolicyDefault, changes: changes}
	}

	msgs := stored
	d := contextDerivation{policy: ContextPolicyDefault}
	var notice string
	if estToks, thresh := estimateTokens(msgs), int(float64(maxTokenBudget)*budgetWarnRatio); estToks > thresh {
		notice = fmt.Sprintf("Token budget near threshold (~%d >= %d). Truncating tool arguments.", estToks, thresh)
		msgs, d.changes = truncateToolArguments(msgs, current)
		d.policy = ContextPolicyBudgetWarn
	}
	if postTrim := estimateTokens(msgs); postTrim > maxTokenBudget {
		notice = fmt.Sprintf("Token budget exceeded (~%d est. tokens). Applying emergency context pruning.", postTrim)
		depth = emergencyProtectedEnds
		d.policy = ContextPolicyBudgetEmergency
	}
	if notice != "" {
		d.notices = []string{notice}
	}

	pruned, prunedRefs := pruneContextMessages(msgs, depth)
	d.messages = pruned
	d.changes = append(d.changes, prunedRefs...)
	if d.policy == ContextPolicyBudgetEmergency && estimateTokens(pruned) > maxTokenBudget {
		// pruned is a fresh slice, so its messages can be rewritten.
		d.changes = append(d.changes, dropOldImages(pruned, len(pruned)-emergencyProtectedEnds)...)
	}
	return d
}

// trailingToolStart returns the index where the trailing run of tool
// messages begins, len(msgs) when msgs does not end with a tool result.
func trailingToolStart(msgs []history.Message) int {
	i := len(msgs)
	for i > 0 && msgs[i-1].Role == "tool" {
		i--
	}
	return i
}

// emitSoftLandingNudge fires the user-visible thought event marking the
// soft-landing window, once, on the iteration it starts (clamped at 0 so a
// MaxIters below the margin still announces it). The matching system-prompt
// augmentation lives in withSoftLandingHint; this is purely the telemetry
// signal.
func (al *AgentLoop) emitSoftLandingNudge(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent, iteration int) {
	if al.MaxIters <= 0 || iteration != max(al.MaxIters-softLandingMargin, 0) {
		return
	}
	al.emit(ctx, sessionKey, streamChan, Event(ThoughtEvent{Message: "System: Nudging Agent for a soft landing before MaxIters limit is reached."}))
}

// toolCallBudget is how many tool calls one iteration may run: the smaller
// of MaxToolCallsPerTurn and what MaxToolCallsPerRun has left. The zero
// value is unlimited.
type toolCallBudget struct {
	limit int
	// runCap is MaxToolCallsPerRun when that cap sets limit, else 0.
	runCap int
	// closing marks the call made after MaxToolCallsPerRun is spent: tool
	// calls are forbidden and the request carries toolCapClosingNote.
	closing bool
}

// toolCapClosingNote is the transient instruction of the closing call made
// once MaxToolCallsPerRun is spent. Never persisted.
const toolCapClosingNote = "[tool-cap] The tool-call limit for this run is reached and tools can no longer be called. " +
	"Answer the user now from the results above, and say plainly what is left unfinished."

// toolCapErr is the terminal error of a run that spent MaxToolCallsPerRun
// without a closing answer.
func toolCapErr(used, limit int) error {
	return fmt.Errorf("%w: %d/%d", ErrMaxToolCallsPerRun, used, limit)
}

// toolCallBudgetFor returns the budget of an iteration that starts after
// used tool calls have run this Run.
func (al *AgentLoop) toolCallBudgetFor(used int) toolCallBudget {
	b := toolCallBudget{limit: al.MaxToolCallsPerTurn}
	if al.MaxToolCallsPerRun > 0 {
		if left := max(al.MaxToolCallsPerRun-used, 0); b.limit <= 0 || left <= b.limit {
			b = toolCallBudget{limit: left, runCap: al.MaxToolCallsPerRun}
		}
	}
	return b
}

// withClosingNote appends toolCapClosingNote to a closing call's request.
// The note is transient: msgs is clipped so the append never reaches
// stored history.
func (b toolCallBudget) withClosingNote(msgs []history.Message) []history.Message {
	if !b.closing {
		return msgs
	}
	return append(slices.Clip(msgs), history.Message{Role: "system", Content: toolCapClosingNote})
}

// allows reports whether a call at index idx of the response fits.
func (b toolCallBudget) allows(idx int) bool {
	return (b.limit <= 0 && b.runCap == 0) || idx < b.limit
}

// dropReason is the tool result recorded for a call over the budget.
func (b toolCallBudget) dropReason() string {
	if b.runCap > 0 {
		return fmt.Sprintf("tools: not executed — the per-run tool-call budget (max=%d) is spent; answer from the results you have.", b.runCap)
	}
	return fmt.Sprintf("tools: dropped by per-turn tool-call budget (max=%d); retry fewer calls next turn.", b.limit)
}

// applyToolCallBudget splits the LLM's tool-call list into the slice
// that will execute and the slice dropped by st's budget, so no call runs
// past either cap. Emits a thought event when truncation happens. With an
// unlimited budget, scheduled is the full list and dropped is nil.
func (al *AgentLoop) applyToolCallBudget(ctx context.Context, st *iterationState, calls []PendingToolCall) (scheduled, dropped []PendingToolCall) {
	if st.budget.allows(len(calls) - 1) {
		return calls, nil
	}
	n := st.budget.limit
	dropped, scheduled = calls[n:], calls[:n]
	al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
		Message: fmt.Sprintf("Tool-call budget exceeded: executing first %d of %d; dropping %d.", n, len(calls), len(dropped)),
	}))
	return scheduled, dropped
}
