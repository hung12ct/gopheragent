package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// runIteration executes one iteration of the agent loop, running at most
// budget's tool calls. Returns scheduledToolCalls (the number of tool calls
// actually dispatched to wave execution this iteration — used by the caller
// to enforce MaxToolCallsPerRun) and done=true when the loop must terminate
// (final answer reached, fatal error encountered, or ctx cancelled).
// Mutates *msgs in place — caller observes the new slice header on return.
//
// Per-iteration shape:
//  1. ctx-cancel check
//  2. token-budget enforcement + soft-landing nudge
//  3. callLLM (with retry on transient errors)
//  4. terminal branch when no tool calls (handleFinalAnswer)
//  5. tool-call budget split + assistant msg append
//  6. tool-wave execution
//  7. fatal-error gate / dropped-call synthesis / tool-result drain
func (al *AgentLoop) runIteration(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent, msgs *[]history.Message, iteration int, tracker *loopDetector, budget toolCallBudget, run *runState) (int, bool) {
	if ctx.Err() != nil {
		// Persist before signaling so adopters that read history on the
		// terminal event observe the durable state, not a partial in-memory
		// snapshot. See handleFinalAnswer for the canonical sequencing.
		saveErr := al.saveSession(ctx, sessionKey, *msgs)
		al.emitTerminal(ctx, sessionKey, streamChan, withSaveErr(fmt.Errorf("%w: %w", ErrContextCancelled, ctx.Err()), saveErr))
		return 0, true
	}

	// Open the per-iteration span; the reassigned ctx carries it into the LLM
	// call and tool waves so their spans nest as children. No-op when telemetry
	// is disabled (see startIterationSpan).
	ctx, endSpan := al.startIterationSpan(ctx, sessionKey, iteration)
	var iterErr error
	defer func() { endSpan(iterErr) }()

	if al.Inbox != nil {
		for _, item := range al.Inbox() {
			*msgs = append(*msgs, history.Message{Role: "user", Content: "[Update from Main Agent]: " + item})
		}
	}

	// Pruning is transient: the trimmed slice fuels just this LLM call.
	// *msgs stays at full fidelity so SetHistory / saveSession persist the
	// untouched conversation — without this distinction every prune would
	// shrink the on-disk history forever.
	msgsForLLM := al.enforceTokenBudget(ctx, sessionKey, streamChan, iteration, *msgs)
	al.emitSoftLandingNudge(ctx, sessionKey, streamChan, iteration)
	msgsForLLM = budget.withClosingNote(msgsForLLM)

	specMap := newSpeculativeMap()
	var specMu sync.Mutex
	st := &iterationState{
		sessionKey: sessionKey,
		iteration:  iteration,
		streamChan: streamChan,
		specMap:    specMap,
		specMu:     &specMu,
		tracker:    tracker,
		budget:     budget,
		run:        run,
	}
	// Catch-all: no speculation outlives the iteration. The terminal paths
	// below discard explicitly before emitting, so a finished speculation's
	// degradation is reported ahead of the terminal event.
	defer st.discardSpeculations(ctx)

	snap := al.snapshotRequest(*msgs)
	finalContent, result, err := al.callLLMWithRetry(ctx, st, msgsForLLM)
	al.checkRequestInvariant(ctx, snap, *msgs, st.sentMessages)
	if err != nil || len(result.ToolCalls) == 0 {
		// No wave will await this response's speculations.
		st.discardSpeculations(ctx)
	}
	if err != nil {
		iterErr = al.endOnLLMError(ctx, sessionKey, streamChan, *msgs, err)
		return 0, true
	}
	if budget.closing && (len(result.ToolCalls) > 0 || strings.TrimSpace(finalContent) == "") {
		iterErr = al.endWithoutClosingAnswer(ctx, sessionKey, streamChan, *msgs, budget.runCap)
		return 0, true
	}

	if al.DeferApprovals {
		result.ToolCalls = withApprovalIDs(result.ToolCalls)
	}
	scheduled, droppedCalls := al.applyToolCallBudget(ctx, st, result.ToolCalls)

	if len(result.ToolCalls) == 0 {
		iterErr = al.handleFinalAnswer(ctx, st, *msgs, finalContent, result.ProviderMeta)
		return 0, true
	}

	*msgs = appendAssistantToolCallMsg(*msgs, finalContent, result.ToolCalls, result.ProviderMeta)
	// End before running tools when the calls cannot be recorded: their side
	// effects would happen with nothing on record to answer for them.
	if iterErr = al.saveSession(ctx, sessionKey, *msgs); iterErr != nil {
		st.discardSpeculations(ctx)
		al.emitTerminal(ctx, sessionKey, streamChan, iterErr)
		return 0, true
	}

	st.tracker.BeginTurn()
	ws := newWaveState(len(scheduled))
	ws.base, ws.calls = *msgs, result.ToolCalls
	al.executeToolWaves(ctx, st, ws, scheduled)
	st.discardSpeculations(ctx)
	done, iterErr := al.recordToolTurn(ctx, st, msgs, result.ToolCalls, droppedCalls, ws)
	return len(scheduled), done
}

// endOnLLMError saves the history and ends the run on a failed LLM call. A
// cancel that lands while the provider stream is in flight surfaces as a
// provider error; it is classified as cancellation (not an LLM failure) so
// adopters' errors.Is(err, ErrContextCancelled) checks fire, mirroring the
// pre-call cancel path. Returns the error for the iteration span.
func (al *AgentLoop) endOnLLMError(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent, msgs []history.Message, err error) error {
	saveErr := al.saveSession(ctx, sessionKey, msgs)
	if cause := ctx.Err(); cause != nil || errors.Is(err, context.Canceled) {
		if cause == nil {
			cause = err
		}
		cancelErr := fmt.Errorf("%w: %w", ErrContextCancelled, cause)
		al.emitTerminal(ctx, sessionKey, streamChan, withSaveErr(cancelErr, saveErr))
		return cancelErr
	}
	if !errors.Is(err, ErrHookRejected) { // a refused call is not a failed one
		err = &LLMFailureError{Cause: err}
	}
	al.emitTerminal(ctx, sessionKey, streamChan, withSaveErr(err, saveErr))
	return err
}

// recordToolTurn appends a finished tool wave's results to *msgs in call
// order, persists them, and reports whether the run must end. It ends on a
// fatal wave error (every unanswered call is sealed so the transcript stays
// valid) and on deferred approvals, whose calls are left without a result
// for Resume to answer. The returned error is for the iteration span; the
// terminal event has already been emitted.
func (al *AgentLoop) recordToolTurn(ctx context.Context, st *iterationState, msgs *[]history.Message, calls, dropped []PendingToolCall, ws *waveState) (bool, error) {
	if ws.fatalErr != nil {
		// The assistant message persisted above carries tool_calls, so the
		// transcript is only valid once every call has a tool reply. Keep the
		// results that completed before the abort (real work, and the looping
		// call's own result is what the detector tripped on) and account for
		// the rest, so the saved history needs no downstream repair.
		reason := fatalAbortToolReason
		if errors.Is(ws.fatalErr, ErrSaveHistory) {
			reason = saveAbortToolReason
		}
		synthesizeMissingToolErrors(ws.toolMsgs, calls, reason)
		*msgs = appendToolResultsInOrder(*msgs, calls, ws.toolMsgs)
		saveErr := al.saveSession(ctx, st.sessionKey, *msgs)
		al.emitTerminal(ctx, st.sessionKey, st.streamChan, withSaveErr(ws.fatalErr, saveErr))
		return true, ws.fatalErr
	}

	synthesizeDroppedToolErrors(ws.toolMsgs, dropped, st.budget.dropReason())
	*msgs = appendToolResultsInOrder(*msgs, calls, ws.toolMsgs)
	if len(ws.pending) > 0 {
		// Persist even when ctx was cancelled: the saved turn is what Resume
		// reads, possibly from another process.
		saveErr := al.saveSession(ctx, st.sessionKey, *msgs)
		al.emitTerminal(ctx, st.sessionKey, st.streamChan, withSaveErr(fmt.Errorf("%w: %d call(s)", ErrApprovalPending, len(ws.pending)), saveErr))
		return true, saveErr
	}
	if err := al.saveSession(ctx, st.sessionKey, *msgs); err != nil {
		al.emitTerminal(ctx, st.sessionKey, st.streamChan, err)
		return true, err
	}
	return false, nil
}
