package agent

import (
	"context"
	"strings"
)

// streamDrainer reads provider stream events, accumulates content,
// dispatches speculation for ready tool calls, and forwards every event
// to the parent stream. The four jobs that lived inline in the old
// callLLM closure are now named methods on this type.
//
// Allocation profile matches the original: one heap object per LLM
// call. Single-goroutine use — drain owns the receive loop.
type streamDrainer struct {
	al      *AgentLoop
	st      *iterationState
	ctx     context.Context
	buf     strings.Builder
	emitted bool

	// ready counts tool_call_ready events, in call order, so calls past the
	// iteration's tool-call budget (which applyToolCallBudget drops) never
	// start.
	ready int
}

// newStreamDrainer constructs a drainer for one LLM call.
func newStreamDrainer(al *AgentLoop, st *iterationState, ctx context.Context) *streamDrainer {
	return &streamDrainer{al: al, st: st, ctx: ctx}
}

// drain reads pChan to completion, returning when ctx cancels or the
// channel closes. Closes done so the caller can synchronise on a
// finished drainer before reading buf/emitted.
func (d *streamDrainer) drain(pChan <-chan StreamEvent, done chan<- struct{}) {
	defer close(done)
	for ev := range pChan {
		if !d.handleEvent(ev) {
			// ctx cancelled; drain remaining events to unblock producer.
			for range pChan {
			}
			return
		}
	}
}

// handleEvent processes one event and forwards it. Returns false when
// ctx has cancelled and the caller should stop forwarding.
func (d *streamDrainer) handleEvent(ev StreamEvent) bool {
	switch p := ev.Payload.(type) {
	case ContentEvent:
		d.buf.WriteString(p.Text)
		d.emitted = true
	case ToolCallReadyEvent:
		d.emitted = true
	}
	d.maybeSpeculate(ev)
	select {
	case d.st.streamChan <- ev:
		for _, h := range d.al.EventHandlers {
			safeCallHandler(h, d.ctx, d.st.sessionKey, ev)
		}
		return true
	case <-d.ctx.Done():
		return false
	}
}

// maybeSpeculate dispatches spawnSpeculative for eligible
// tool_call_ready events. Pure dispatch; never blocks.
func (d *streamDrainer) maybeSpeculate(ev StreamEvent) {
	p, ok := ev.Payload.(ToolCallReadyEvent)
	if !ok {
		return
	}
	idx := d.ready
	d.ready++
	if !d.st.budget.allows(idx) {
		// Past the tool-call budget: the call will be dropped, so running it
		// would leave side effects for a result nobody reads.
		return
	}
	if !d.al.shouldSpeculate(d.st.sessionKey, p.ID, p.Name, p.ArgsJSON) {
		return
	}
	if !d.permitSpeculation(p) {
		return
	}
	release, ok := d.acquireSpecSlot()
	if !ok {
		// Every slot is busy: leave the call to the wave executor, which
		// applies the same cap, rather than block the token stream.
		return
	}
	d.al.spawnSpeculative(d.ctx, p.ID, p.Name, p.ArgsJSON, d.st.specMu, d.st.specMap, release)
}

// acquireSpecSlot takes a speculation slot without blocking. The returned
// release is nil when no cap applies.
func (d *streamDrainer) acquireSpecSlot() (release func(), ok bool) {
	n := d.al.MaxParallelToolCalls
	if n <= 0 {
		return nil, true
	}
	// The slots live on the iteration, not the drainer: a retried LLM call
	// gets a new drainer while discarded speculations of the failed attempt
	// may still be winding down, and they keep counting against the cap.
	if d.st.specSlots == nil {
		d.st.specSlots = make(chan struct{}, n)
	}
	select {
	case d.st.specSlots <- struct{}{}:
		slots := d.st.specSlots
		return func() { <-slots }, true
	default:
		return nil, false
	}
}

// permitSpeculation reports whether the permission policy lets p run
// before the model finishes the turn. Allow and Prompt speculate (Prompt
// defers to RequiresConfirmation, which shouldSpeculate already rejects);
// Deny and Confirm do not. The verdict is cached so the wave executor
// reuses it instead of calling Check again.
//
// Check runs here on the streaming path, so a slow checker (say, one
// that exports an audit record synchronously) delays token forwarding.
// Rejected alternative: run Check inside the speculative goroutine and
// store the verdict on speculativeExec, which needs a second "verdict
// ready" channel and moving the specMap peek before the permission check.
//
// A retried LLM attempt discards its speculations and checks again, so an
// auditing checker may record a verdict for a call that never ran.
func (d *streamDrainer) permitSpeculation(p ToolCallReadyEvent) bool {
	if d.al.Permissions == nil {
		return true
	}
	v := d.al.Permissions.Check(d.ctx, p.Name, p.ArgsJSON)
	d.st.cacheVerdict(p.ID, p.Name, p.ArgsJSON, v)
	return v == PermissionAllow || v == PermissionPrompt
}

// content returns the accumulated content text. Safe to call after
// drain has signalled done.
func (d *streamDrainer) content() string { return d.buf.String() }

// contentEmitted reports whether the consumer has seen any part of the
// answer: a content event or an announced tool call (ToolCallReadyEvent).
// Used to decide retry safety: a retry would replay that output, or
// announce calls that never run next to the retry's own.
func (d *streamDrainer) contentEmitted() bool { return d.emitted }
