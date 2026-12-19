package agent

import (
	"context"
	"fmt"
	"iter"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// Regenerate rewinds sessionKey's persisted history to just before the last
// user message and replays that user message through a fresh iteration. The
// returned iterator yields the replay stream, with EventTypeRegenerated as
// the first frame so UIs can mark the previous assistant bubble as
// superseded before replacement content arrives.
//
// Returns ErrNothingToRegenerate (and a nil iterator) without touching
// history when no user message exists. The truncation and the replayed
// message are persisted in one SaveHistory before the first LLM call. If
// that save fails, the stream ends with ErrSaveHistory after the Regenerated
// frame and the old history, its answer included, still stands. BeforeHooks fire with the recovered user message's
// Content before the truncation, so a refused Regenerate keeps the answer
// it would have replaced. Per-session counters
// (BudgetTracker) are NOT rewound automatically; MaxToolCallsPerRun counts
// per Run, so the replay starts from zero.
//
// Usage:
//
//	seq, err := loop.Regenerate(ctx, sessionKey)
//	if err != nil { return err }
//	for ev := range seq { /* ... */ }
func (al *AgentLoop) Regenerate(ctx context.Context, sessionKey string) (iter.Seq[StreamEvent], error) {
	existing, err := al.Sessions.History(ctx, sessionKey)
	if err != nil {
		return nil, fmt.Errorf("agent: regenerate: load history: %w", err)
	}
	if lastUserIndex(existing) < 0 {
		return nil, ErrNothingToRegenerate
	}
	emitThoughts := al.EmitThoughts
	return func(yield func(StreamEvent) bool) {
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		internalChan := make(chan StreamEvent, runIterationStreamBuffer)
		go al.regenerateLogicLoop(runCtx, sessionKey, internalChan)
		yieldEvents(internalChan, yield, emitThoughts, cancel)
	}, nil
}

// regenerateLogicLoop rewinds and replays under the session's run lock, so
// the rewind is computed from the history as it stands once any run in
// flight on the key has saved, never from a snapshot it would overwrite.
func (al *AgentLoop) regenerateLogicLoop(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent) {
	defer close(streamChan)
	unlock, ok := al.lockSession(ctx, sessionKey, streamChan)
	if !ok {
		return
	}
	defer unlock()
	ctx = WithSessionKey(ctx, sessionKey)

	existing, err := al.Sessions.History(ctx, sessionKey)
	if err != nil {
		al.emitTerminal(ctx, sessionKey, streamChan, fmt.Errorf("agent: regenerate: load history: %w", err))
		return
	}
	userIdx := lastUserIndex(existing)
	if userIdx < 0 {
		al.emitTerminal(ctx, sessionKey, streamChan, ErrNothingToRegenerate)
		return
	}
	userMsg := existing[userIdx]
	if !al.passBeforeHooks(ctx, sessionKey, userMsg.Content, streamChan) {
		return
	}
	truncatedAt := history.SafeTruncate(existing, userIdx)
	rewind := &RegeneratedEvent{
		PreviousAssistantIndex: supersededAnswerIndex(existing, userIdx),
		TruncatedAt:            truncatedAt,
	}
	al.runTurn(ctx, sessionKey, existing[:truncatedAt:truncatedAt], userMsg, rewind, streamChan)
}

// Continue resumes the agent loop on sessionKey's current persisted history
// without appending a new user message. Use it when the previous run hit
// MaxIters / MaxToolCallsPerRun / a HITL timeout / a user-issued Stop
// and the user wants the agent to keep going from where it left off.
//
// Returns ErrNothingToContinue when the session's last persisted message is
// a clean final-assistant turn (no dangling tool calls and no awaiting tool
// results); the caller should send a new user message instead.
// patchDanglingToolCalls is applied to the live history before iteration so
// any half-finished tool wave from the prior run is sealed.
//
// EventTypeContinued is yielded as the first frame so UIs can attach
// subsequent content to the existing assistant bubble.
func (al *AgentLoop) Continue(ctx context.Context, sessionKey string) (iter.Seq[StreamEvent], error) {
	existing, err := al.Sessions.History(ctx, sessionKey)
	if err != nil {
		return nil, fmt.Errorf("agent: continue: load history: %w", err)
	}
	if !canContinue(existing) {
		return nil, ErrNothingToContinue
	}

	emitThoughts := al.EmitThoughts
	return func(yield func(StreamEvent) bool) {
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		internalChan := make(chan StreamEvent, runIterationStreamBuffer)
		go al.continueLogicLoop(runCtx, sessionKey, internalChan)
		yieldEvents(internalChan, yield, emitThoughts, cancel)
	}, nil
}

// continueLogicLoop drives an iteration sequence on sessionKey's existing
// persisted history. Mirrors runLogicLoop but skips the user-message append
// and the SessionCreated emission. patchDanglingToolCalls makes the live
// history safe before the next LLM call.
func (al *AgentLoop) continueLogicLoop(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent) {
	defer close(streamChan)
	unlock, ok := al.lockSession(ctx, sessionKey, streamChan)
	if !ok {
		return
	}
	defer unlock()
	ctx = WithSessionKey(ctx, sessionKey)

	// Mirror runLogicLoop: per-Run cost accumulator fires on every
	// terminal exit. Without this,
	// Regenerate and Continue Runs would never emit RunCostEvent and
	// adopters tracking billing would miss them silently.
	var emitCost func()
	ctx, emitCost = al.installRunCostAccumulator(ctx, sessionKey, streamChan)
	defer emitCost()

	// Mirror runLogicLoop so a resumed Run reports partial-success state
	// the same way a fresh one does.
	var sweepDegraded func()
	ctx, sweepDegraded = al.installDegradationAccumulator(ctx, sessionKey, streamChan)
	defer sweepDegraded()

	msgs, err := al.Sessions.History(ctx, sessionKey)
	if err != nil {
		al.emitTerminal(ctx, sessionKey, streamChan, fmt.Errorf("agent: continue: load history: %w", err))
		return
	}
	// History may have moved while this run waited for the session lock
	// (a Run in flight answered the turn).
	if !canContinue(msgs) {
		al.emitTerminal(ctx, sessionKey, streamChan, ErrNothingToContinue)
		return
	}
	if !al.passBeforeHooks(ctx, sessionKey, latestUserMessage(msgs), streamChan) {
		return
	}
	streamChan <- continuedEvent(len(msgs) - 1)
	msgs = patchDanglingToolCalls(msgs)
	if err := al.saveSession(ctx, sessionKey, msgs); err != nil {
		al.emitTerminal(ctx, sessionKey, streamChan, err)
		return
	}
	ctx = al.withRunMemory(ctx, sessionKey, streamChan)

	al.iterateMessages(ctx, sessionKey, streamChan, msgs, &runState{})
}

// continuedEvent builds the typed transition frame emitted at the start of a
// Continue stream.
func continuedEvent(continuedFromIndex int) StreamEvent {
	return Event(ContinuedEvent{ContinuedFromIndex: continuedFromIndex})
}

// lastUserIndex returns the highest index of a "user" message, or -1.
func lastUserIndex(msgs []history.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return i
		}
	}
	return -1
}

// supersededAnswerIndex returns the index of the last assistant message
// after the user message at userIdx, or -1 when that turn never got one: an
// earlier turn's answer survives the rewind and is not superseded.
func supersededAnswerIndex(msgs []history.Message, userIdx int) int {
	for i := len(msgs) - 1; i > userIdx; i-- {
		if msgs[i].Role == "assistant" {
			return i
		}
	}
	return -1
}

// canContinue reports whether the session has unfinished work that warrants
// a Continue resume. Clean final-assistant endings (no dangling tool_calls,
// no awaiting tool results) return false so the caller gets
// ErrNothingToContinue and prompts the user for a new message instead of
// re-running the LLM on a settled conversation.
func canContinue(msgs []history.Message) bool {
	if len(msgs) == 0 {
		return false
	}
	last := msgs[len(msgs)-1]
	switch last.Role {
	case "assistant":
		// A trailing assistant turn with dangling tool_calls means the
		// prior iteration was interrupted mid-wave; resuming reuses
		// patchDanglingToolCalls to seal it before the next LLM call.
		// A trailing assistant turn with no tool_calls is a clean final.
		return len(last.ToolCalls) > 0
	case "user", "tool":
		// User awaiting a response, or a tool result that never made it
		// back to the model — both legitimate resume points.
		return true
	default:
		// System-only history (or unknown roles) — nothing meaningful to resume.
		return false
	}
}
