package agent

import (
	"sync"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// iterationState carries the per-iteration data shared across the
// callLLM and tool-execution methods. The fields collapse the closure-
// captured variables that used to live inside runLogicLoop into one
// addressable struct so each extracted method can take a single
// *iterationState pointer instead of a forest of separate args.
type iterationState struct {
	sessionKey string
	iteration  int
	streamChan chan<- StreamEvent
	specMap    map[string]*speculativeExec
	specMu     *sync.Mutex
	tracker    *loopDetector
	budget     toolCallBudget
	run        *runState
	// specSlots bounds concurrent speculations by MaxParallelToolCalls
	// across the iteration's LLM attempts; nil when uncapped. Allocated on
	// the first speculation, and used only by the drainer goroutine of the
	// current attempt.
	specSlots chan struct{}

	// permVerdicts caches the permission verdict taken when a call was
	// considered for speculation, keyed by call ID, so the wave executor
	// does not run Check a second time. Guarded by specMu.
	permVerdicts map[string]permVerdict

	// sentMessages records the exact list handed to the provider on the
	// most recent attempt, for AgentLoop.checkRequestInvariant to compare
	// against. Only populated when RequestInvariant is set. Written and
	// read on the loop goroutine, between which no tool goroutine runs.
	sentMessages []history.Message

	// reqMsgs and reqTools are the request the latest LLM call was built
	// from: history after windowing, compaction and budget pruning, before
	// buildMsgsForLLM, and the tool set offered. Self-critique rounds
	// extend this request instead of the stored history, so they stay
	// inside the same window and budget and reuse its prompt-cache prefix.
	reqMsgs  []history.Message
	reqTools *tools.Registry

	// decisions holds approvals answered through Resume, keyed by
	// PendingToolCall.approvalKey. Read-only once the waves start; nil
	// outside Resume.
	decisions map[string]bool
	// answers holds results given through ResumeWithResults, keyed alike.
	answers map[string]string
}

// answeredIn returns the calls of wave that ResumeWithResults answered, and
// the other calls that repeat one of them and so share its answer. Repeats
// are matched with references resolved, as PendingApprovals folds them; a
// call that refers to one still without a result is left alone.
func (st *iterationState) answeredIn(ws *waveState, wave []PendingToolCall) (calls []PendingToolCall, dups []gatedDuplicate) {
	leaders := make(map[string]string, len(st.answers))
	for _, tc := range wave {
		if _, ok := st.answers[tc.approvalKey()]; ok {
			calls = append(calls, tc)
			if args, err := ws.resolveArgs(tc.ArgsJSON); err == nil {
				leaders[toolCacheKey(tc.Name, args)] = tc.ID
			}
		}
	}
	if len(calls) == 0 {
		return nil, nil
	}
	for _, tc := range wave {
		if _, ok := st.answers[tc.approvalKey()]; ok {
			continue
		}
		args, err := ws.resolveArgs(tc.ArgsJSON)
		if err != nil {
			continue
		}
		if id, ok := leaders[toolCacheKey(tc.Name, args)]; ok {
			dups = append(dups, gatedDuplicate{call: tc, leaderID: id})
		}
	}
	return calls, dups
}

// permVerdict is a cached PermissionChecker result for one call. name
// and args pin the inputs so a call whose args changed re-checks.
type permVerdict struct {
	name, args string
	d          PermissionDecision
}

// cacheVerdict records d for call id. The map is created lazily so the
// iterationState constructors stay unchanged.
func (st *iterationState) cacheVerdict(id, name, args string, d PermissionDecision) {
	st.specMu.Lock()
	if st.permVerdicts == nil {
		st.permVerdicts = make(map[string]permVerdict)
	}
	st.permVerdicts[id] = permVerdict{name: name, args: args, d: d}
	st.specMu.Unlock()
}

// cachedVerdict returns the verdict cached for id when it was taken for
// exactly name and args.
func (st *iterationState) cachedVerdict(id, name, args string) (PermissionDecision, bool) {
	st.specMu.Lock()
	v, ok := st.permVerdicts[id]
	st.specMu.Unlock()
	if !ok || v.name != name || v.args != args {
		return PermissionPrompt, false
	}
	return v.d, true
}

// waveState carries the per-wave shared mutable state used by the
// goroutines that execute tool calls in parallel. Always passed as
// *waveState so the embedded mutexes are addressable.
type waveState struct {
	toolMsgs    map[string]history.Message
	resultsByID map[string]string
	completedMu sync.Mutex
	hitlMu      sync.Mutex

	// base is the history through the assistant message that issued calls,
	// and calls every call of that message. When base is set, each wave
	// that another follows is saved (see checkpointWave). Read-only once
	// the waves start.
	base  []history.Message
	calls []PendingToolCall

	// fatalErr ends the wave loop and the run: an anti-loop kill
	// (ErrLoopDetected) or a failed checkpoint save (ErrSaveHistory). Set
	// between waves on the loop goroutine; it is the terminal error as is.
	fatalErr error

	// pending holds calls whose approval was deferred (DeferApprovals); they
	// get no tool message this run. Guarded by completedMu.
	pending []PendingToolCall
}

// newWaveState returns an initialised waveState with maps sized for the
// expected per-wave call count.
func newWaveState(capacity int) *waveState {
	return &waveState{
		toolMsgs:    make(map[string]history.Message, capacity),
		resultsByID: make(map[string]string, capacity),
	}
}

// recordToolMsg writes a tool result message under completedMu and,
// when isResult is true, also publishes the content to resultsByID so
// downstream <output_of:...> substitutions can find it. Centralising
// this triple removes a class of "did I forget to update resultsByID"
// bugs at the call sites.
func (ws *waveState) recordToolMsg(id string, msg history.Message, isResult bool) {
	ws.completedMu.Lock()
	ws.toolMsgs[id] = msg
	if isResult {
		ws.resultsByID[id] = msg.Content
	}
	ws.completedMu.Unlock()
}

// markPending records a call whose approval was deferred to Resume.
func (ws *waveState) markPending(tc PendingToolCall) {
	ws.completedMu.Lock()
	ws.pending = append(ws.pending, tc)
	ws.completedMu.Unlock()
}

// unfinished drops calls that already have a result, which only happens
// when ws was seeded from history by Resume. Returns wave itself when
// nothing is dropped. Called between waves, when no goroutine writes ws.
func (ws *waveState) unfinished(wave []PendingToolCall) []PendingToolCall {
	if len(ws.toolMsgs) == 0 {
		return wave
	}
	var out []PendingToolCall
	for i, tc := range wave {
		if _, done := ws.toolMsgs[tc.ID]; !done {
			if out != nil {
				out = append(out, tc)
			}
			continue
		}
		if out == nil {
			out = append(make([]PendingToolCall, 0, len(wave)), wave[:i]...)
		}
	}
	if out == nil {
		return wave
	}
	return out
}

// resolveArgs substitutes the <output_of:...> references in args with the
// results recorded so far.
func (ws *waveState) resolveArgs(args string) (string, error) {
	ws.completedMu.Lock()
	defer ws.completedMu.Unlock()
	return substituteRefs(args, func(id string) (string, bool) {
		r, ok := ws.resultsByID[id]
		return r, ok
	})
}

// substituteWaveArgs resolves <output_of:...> references in each call's
// args using results from earlier waves. Calls whose substitution fails
// are short-circuited with a synthesized tool-error result and excluded
// from the returned slice. emitNote is a callback for the per-failure
// thought event so this function stays decoupled from the agent loop.
func substituteWaveArgs(ws *waveState, wave []PendingToolCall, emitNote func(toolName string, err error)) []PendingToolCall {
	out := make([]PendingToolCall, 0, len(wave))
	for _, tc := range wave {
		newArgs, subErr := ws.resolveArgs(tc.ArgsJSON)
		if subErr != nil {
			ws.recordToolMsg(tc.ID, history.Message{
				Role:       "tool",
				Content:    substitutionFailedMessage(tc.Name, subErr),
				ToolCallID: tc.ID,
				IsError:    true,
			}, false)
			emitNote(tc.Name, subErr)
			continue
		}
		tc.ArgsJSON = newArgs
		out = append(out, tc)
	}
	return out
}

// appendAssistantToolCallMsg builds the assistant message that records
// the LLM's tool-call request and appends it to msgs. Pure: the caller
// supplies content, calls and the provider's turn meta; the function
// performs no I/O.
func appendAssistantToolCallMsg(msgs []history.Message, content string, calls []PendingToolCall, meta []byte) []history.Message {
	m := history.Message{Role: "assistant", Content: content, ProviderMeta: meta}
	for _, tc := range calls {
		m.ToolCalls = append(m.ToolCalls, history.ToolCall{
			ID:           tc.ID,
			Name:         tc.Name,
			Arguments:    tc.ArgsJSON,
			ProviderMeta: tc.ProviderMeta,
			ApprovalID:   tc.approvalID,
		})
	}
	return append(msgs, m)
}

// appendToolResultsInOrder drains toolMsgs in the original LLM call
// order and appends present results to msgs. Calls with no matching
// entry are skipped silently.
func appendToolResultsInOrder(msgs []history.Message, calls []PendingToolCall, toolMsgs map[string]history.Message) []history.Message {
	for _, tc := range calls {
		if m, ok := toolMsgs[tc.ID]; ok && m.Role != "" {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

// synthesizeDroppedToolErrors writes a tool-error message carrying reason
// for each dropped tool call so the drain loop emits them in their original
// position and the model reads a clear reason next turn. Caller writes
// directly into the per-wave map; no lock is needed because every wave
// goroutine has returned by the time this runs.
func synthesizeDroppedToolErrors(toolMsgs map[string]history.Message, dropped []PendingToolCall, reason string) {
	for _, tc := range dropped {
		toolMsgs[tc.ID] = history.Message{
			Role:       "tool",
			Content:    reason,
			ToolCallID: tc.ID,
			IsError:    true,
		}
	}
}

// fatalAbortToolReason is the tool-result content recorded for a call the
// loop abandoned when a wave aborted. It names the cause and tells the
// model the call never ran, so a resumed session does not read the gap as
// a silent success.
const fatalAbortToolReason = "tools: not executed — the turn was aborted mid-wave after a repeated-call loop was detected; do not repeat the same call."

// saveAbortToolReason answers the calls a failed checkpoint save kept
// from running.
const saveAbortToolReason = "tools: not executed — the turn ended early because the session could not be saved."

// synthesizeMissingToolErrors fills every call in calls that has no
// recorded result with a tool-error message naming reason, leaving
// completed results untouched. An assistant message carrying tool_calls
// is only a valid transcript when every call has a matching tool reply,
// so an abort that skips calls must still account for them. Same
// no-lock precondition as synthesizeDroppedToolErrors: every wave
// goroutine has returned by the time this runs.
func synthesizeMissingToolErrors(toolMsgs map[string]history.Message, calls []PendingToolCall, reason string) {
	for _, tc := range calls {
		if m, ok := toolMsgs[tc.ID]; ok && m.Role != "" {
			continue
		}
		toolMsgs[tc.ID] = history.Message{
			Role:       "tool",
			Content:    reason,
			ToolCallID: tc.ID,
			IsError:    true,
		}
	}
}
