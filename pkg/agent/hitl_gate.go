package agent

import (
	"context"
	"log"
	"time"
)

// hitlOutcome captures what happened at the HITL gate. The loop uses it to
// pick a directive matching the actual cause (user denial, timeout,
// configuration gap) instead of feeding the model a generic "denied"
// message that would mislead it into apologising for a non-existent
// rejection or routing around a gate the operator never saw.
type hitlOutcome int

const (
	hitlApproved hitlOutcome = iota
	hitlDenied
	hitlTimedOut
	hitlCancelled // the run was stopped mid-wait; nobody decided
	hitlUnconfigured
	// hitlDeferred leaves the call pending for Resume; it gets no tool
	// message this run.
	hitlDeferred
)

// resolveApproval decides a gated call. A decision handed to Resume wins;
// otherwise DeferApprovals parks the call for a later Resume, and the
// default asks ConfirmHITL and blocks until it answers. VerdictHooks see the
// answer after the gate's lock is released.
func (al *AgentLoop) resolveApproval(ctx context.Context, st *iterationState, ws *waveState, tc PendingToolCall) hitlOutcome {
	_, resumed := st.decisions[tc.approvalKey()]
	outcome := al.askApproval(ctx, st, ws, tc)
	if r, ok := humanRulings[outcome]; ok {
		al.observeVerdict(ctx, tc, r, resumed)
	}
	return outcome
}

func (al *AgentLoop) askApproval(ctx context.Context, st *iterationState, ws *waveState, tc PendingToolCall) hitlOutcome {
	if approved, ok := st.decisions[tc.approvalKey()]; ok {
		if approved {
			return hitlApproved
		}
		al.emit(ctx, st.sessionKey, st.streamChan, Event(HITLDeniedEvent{Tool: tc.Name, Args: tc.ArgsJSON}))
		return hitlDenied
	}
	if al.DeferApprovals {
		ws.markPending(tc)
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ActionRequiredEvent{ID: tc.approvalKey(), Tool: tc.Name, Args: tc.ArgsJSON}))
		return hitlDeferred
	}
	return al.runHITLGate(ctx, st.sessionKey, st.streamChan, ws, tc)
}

// runHITLGate emits the human-confirmation prompt under hitlMu and returns
// a hitlOutcome describing how the gate resolved. The caller selects the
// tool-message directive from the outcome:
//   - hitlApproved   — proceed with execution.
//   - hitlDenied     — operator returned false within the configured window.
//   - hitlTimedOut   — AgentLoop.ConfirmHITLTimeout expired before a response.
//   - hitlCancelled  — the run was stopped before an answer.
//   - hitlUnconfigured — ConfirmHITL is nil; gate denied as a fallback.
//
// On non-approval the gate also emits a typed observational event
// (EventTypeHITLDenied / EventTypeHITLTimedOut) so sub-agent wrappers and
// UI layers can route on the cause without scraping tool-message text.
//
// hitlMu is acquired and released within this method, matching the
// IIFE's defer-release semantics. The method must not be called while
// hitlMu is already held — runPlanModeGate acquires-and-releases on its
// own; the gates are independent locks-and-unlocks across the gap.
func (al *AgentLoop) runHITLGate(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent, ws *waveState, tc PendingToolCall) hitlOutcome {
	ws.hitlMu.Lock()
	defer ws.hitlMu.Unlock()

	al.emit(ctx, sessionKey, streamChan, Event(ThoughtEvent{Message: "CRITICAL: Tool requires human confirmation."}))

	if al.ConfirmHITL == nil {
		al.warnMissingConfirmHITLOnce()
		al.emit(ctx, sessionKey, streamChan, Event(ActionRequiredEvent{ID: tc.approvalKey(), Tool: tc.Name, Args: tc.ArgsJSON}))
		return hitlUnconfigured
	}

	confirmCtx := ctx
	if al.ConfirmHITLTimeout > 0 {
		var cancel context.CancelFunc
		confirmCtx, cancel = context.WithTimeout(ctx, al.ConfirmHITLTimeout)
		defer cancel()
	}

	confirmCtx, endWait := al.startHITLSpan(confirmCtx, tc)
	if al.askHITL(confirmCtx, tc) {
		endWait("approved")
		return hitlApproved
	}

	// confirmCtx fired but the outer ctx did not → our timeout caused it,
	// not a parent cancellation propagated downward. Treat that as the
	// timeout outcome so the directive text matches what the operator saw.
	if al.ConfirmHITLTimeout > 0 && ctx.Err() == nil && confirmCtx.Err() != nil {
		endWait("timed_out")
		al.emit(ctx, sessionKey, streamChan, Event(HITLTimedOutEvent{
			Tool:    tc.Name,
			Args:    tc.ArgsJSON,
			Timeout: al.ConfirmHITLTimeout,
		}))
		return hitlTimedOut
	}

	outcome := hitlDenied
	if ctx.Err() != nil {
		outcome = hitlCancelled
	}
	endWait(string(humanRulings[outcome]))
	al.emit(ctx, sessionKey, streamChan, Event(HITLDeniedEvent{Tool: tc.Name, Args: tc.ArgsJSON}))
	return outcome
}

// hitlReturnGrace is how long the gate waits, once its ctx has ended, for
// ConfirmHITL to return. A callback that watches ctx returns at once, and the
// grace lets it finish what it does on the way out, such as writing the
// audit record of the timeout.
const hitlReturnGrace = time.Second

// askHITL runs ConfirmHITL and returns its answer. A callback blocked on
// something that ignores ctx must not hold the wave past the timeout or a
// cancelled run, so it runs on its own goroutine: hitlReturnGrace after ctx
// ends the gate stops waiting, the answer is no, and one that comes later
// is discarded.
func (al *AgentLoop) askHITL(ctx context.Context, tc PendingToolCall) bool {
	answer := make(chan bool, 1)
	go func() { answer <- al.ConfirmHITL(ctx, tc.Name, tc.ArgsJSON) }()
	select {
	case approved := <-answer:
		return approved
	case <-ctx.Done():
	}
	grace := time.NewTimer(hitlReturnGrace)
	defer grace.Stop()
	select {
	case approved := <-answer:
		return approved
	case <-grace.C:
		return false
	}
}

// warnMissingConfirmHITLOnce logs a one-time warning the first time a
// confirmation gate fires without a ConfirmHITL callback. Tied to a
// loop-scoped sync.Once so each AgentLoop instance can warn
// independently without spamming on every tool call.
func (al *AgentLoop) warnMissingConfirmHITLOnce() {
	al.confirmHITLWarnOnce.Do(func() {
		log.Printf("[agent] WARNING: a tool reached the HITL gate but AgentLoop.ConfirmHITL is nil; the gate will deny silently unless an EventTypeActionRequired listener resolves it out of band. Wire ConfirmHITL or a PermissionRuleSet covering tools that declare RequiresConfirmation()=true.")
	})
}

// confirmHITLKey is the unexported context key used to ferry the parent
// loop's ConfirmFunc down to sub-agent tools. Mirrors the dynamic-context
// propagation pattern so sub-agents (CallSQLAgentTool, CallSubAgentTool)
// can wire the parent's HITL gate onto their worker loop without the
// adopter having to plumb it through manually.
type confirmHITLKey struct{}

// WithConfirmHITL returns a derived ctx that carries fn so a downstream
// sub-agent tool can recover it via ConfirmHITLFromContext and assign it
// onto its worker AgentLoop.ConfirmHITL. A nil fn returns ctx unchanged,
// which is zero-cost when the parent loop has no ConfirmHITL configured.
func WithConfirmHITL(ctx context.Context, fn ConfirmFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, confirmHITLKey{}, fn)
}

// ConfirmHITLFromContext returns the ConfirmFunc stamped onto ctx by the
// parent loop, or nil if none is present. Sub-agent tools call this
// immediately after constructing their worker AgentLoop and assign the
// result so RequiresConfirmation tools inside the sub-agent surface
// through the same approval path as the outer loop.
func ConfirmHITLFromContext(ctx context.Context) ConfirmFunc {
	if v, ok := ctx.Value(confirmHITLKey{}).(ConfirmFunc); ok {
		return v
	}
	return nil
}

// confirmHITLTimeoutKey is the unexported context key for propagating the
// parent loop's HITL approval window down to sub-agent worker loops.
type confirmHITLTimeoutKey struct{}

// WithConfirmHITLTimeout returns a derived ctx that carries d so a downstream
// sub-agent tool can recover it via ConfirmHITLTimeoutFromContext and assign
// it onto its worker AgentLoop.ConfirmHITLTimeout. A zero d returns ctx
// unchanged so the helper stays zero-cost when the parent has not opted in
// to a HITL timeout.
func WithConfirmHITLTimeout(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, confirmHITLTimeoutKey{}, d)
}

// ConfirmHITLTimeoutFromContext returns the timeout stamped onto ctx by the
// parent loop, or 0 if none is present. Sub-agent tools that recover this
// alongside ConfirmHITLFromContext keep the operator's approval window
// consistent whether the gate fires at the outer boundary (call_sql_agent)
// or inside the inner worker (execute_sql).
func ConfirmHITLTimeoutFromContext(ctx context.Context) time.Duration {
	if v, ok := ctx.Value(confirmHITLTimeoutKey{}).(time.Duration); ok {
		return v
	}
	return 0
}
