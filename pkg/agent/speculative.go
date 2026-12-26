package agent

import (
	"context"
	"strings"
	"sync"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

// speculativeExec carries the in-flight or completed result of a tool that
// was kicked off before the LLM finished streaming. The doneCh is closed
// when execution returns; readers receive the cached (result, err) pair
// without racing the writer goroutine.
//
// cancel aborts the running tool — used by discardSpeculations so a
// speculation no wave will await (failed or retried LLM call, call never
// dispatched) does not run on past its iteration.
//
// A single instance is created per tool call ID. Entries are inserted by
// the stream drainer (single writer) and read by the wave executor only
// after the drainer signals completion — no concurrent map access.
type speculativeExec struct {
	id         string
	callID     string // the ID the tool ran under, kept when the call is announced
	name       string
	doneCh     chan struct{}
	cancel     context.CancelFunc
	result     string
	structured any
	err        error
	degraded   *tools.Degradation
	pending    bool

	// events holds what the tool emitted through the sub-agent emitter
	// while speculated (a task_list update, say). The wave executor sends
	// them once the call is announced; a discarded speculation drops them.
	eventsMu sync.Mutex
	events   []StreamEvent
}

// bufferEvent is the speculation's sub-agent emitter.
func (sm *speculativeExec) bufferEvent(ev StreamEvent) {
	sm.eventsMu.Lock()
	sm.events = append(sm.events, ev)
	sm.eventsMu.Unlock()
}

// takeEvents returns and clears the buffered events.
func (sm *speculativeExec) takeEvents() []StreamEvent {
	sm.eventsMu.Lock()
	evs := sm.events
	sm.events = nil
	sm.eventsMu.Unlock()
	return evs
}

// newSpeculativeMap returns an initialized map keyed by tool call ID.
// Kept as a helper so the tests can construct one without touching the
// internal zero-value rules.
func newSpeculativeMap() map[string]*speculativeExec {
	return make(map[string]*speculativeExec)
}

// shouldSpeculate reports whether a ready tool call is safe to execute
// before the rest of the LLM response arrives. The checks are conservative
// because a mistaken speculation has real cost: running a tool with side
// effects (not tools.ToolDescriptor.ReadOnly) for a response that may
// still fail or be retried, running a HITL-gated tool
// without approval, running a tool whose arguments refer to a later call's
// output (via <output_of:...>), or running a tool at all while PlanMode is
// waiting for user approval are all correctness bugs, not just efficiency
// ones. When in doubt, skip — the wave executor will run it normally.
// id is unused today but kept in the signature so future eligibility
// checks (e.g. de-dup against prior failed speculations) can reference it
// without churning every call site.
func (al *AgentLoop) shouldSpeculate(sessionKey, _, name, argsJSON string) bool {
	if !al.SpeculativeTools {
		return false
	}
	if al.IsPlanMode(sessionKey) {
		return false
	}
	if name == ExitPlanModeToolName {
		// exit_plan_mode is a sentinel handled inline by the loop; never
		// execute it as a real tool, speculatively or otherwise.
		return false
	}
	if al.Tools == nil {
		return false
	}
	tool, ok := al.Tools.Get(name)
	if !ok {
		return false
	}
	// Only side-effect-free tools run early: a speculated call may belong
	// to a response that then fails, is retried, or changes course.
	if desc := tool.Descriptor(); !desc.ReadOnly || desc.RequiresConfirmation {
		return false
	}
	// The scheduler resolves <output_of:ID.path> tokens only after every
	// tool call is known, so a speculated call that references a later
	// one would run against unsubstituted arguments and fail.
	if strings.Contains(argsJSON, "<output_of:") {
		return false
	}
	return true
}

// spawnSpeculative kicks off a background execution of tool with argsJSON.
// The returned *speculativeExec is stored in the map keyed by id so the
// wave executor can reuse the result once the full LLM response arrives.
//
// The execution runs without progress-event plumbing (speculative tools
// have no reader at this point) and without cache bookkeeping; the wave
// executor applies the regular cache.Put on the result when it processes
// the call, keeping a single source of truth for caching policy.
func (al *AgentLoop) spawnSpeculative(
	ctx context.Context,
	id, name, argsJSON string,
	mu *sync.Mutex,
	store map[string]*speculativeExec,
	release func(),
) {
	if release == nil {
		release = func() {}
	}
	specCtx, cancel := context.WithCancel(ctx)
	sm := &speculativeExec{
		id:     id,
		callID: newToolCallID(),
		name:   name,
		doneCh: make(chan struct{}),
		cancel: cancel,
	}
	mu.Lock()
	if _, exists := store[id]; exists {
		// Duplicate ready-event for the same call (shouldn't happen, but
		// cheap to guard against) — skip silently.
		cancel()
		mu.Unlock()
		release()
		return
	}
	store[id] = sm
	mu.Unlock()

	tool, ok := al.Tools.Get(name)
	if !ok {
		sm.err = &ToolNotFoundError{ToolName: name}
		close(sm.doneCh)
		cancel()
		release()
		return
	}

	go func() {
		defer release()
		defer cancel()
		defer close(sm.doneCh)
		// Run with the speculation-scoped ctx: no progress reporter, and a
		// sub-agent emitter that only buffers. The wave executor owns
		// user-visible emissions for this call when it processes the result.
		toolCtx := WithSubAgentEmitter(tools.WithToolCallID(specCtx, sm.callID), sm.bufferEvent)
		res, err := executeTool(toolCtx, tool, name, argsJSON)
		sm.result, sm.structured, sm.err, sm.degraded, sm.pending = res.Text, res.Structured, err, res.Degraded, res.Pending
	}()
}

// reportOrphanedSpeculation files the degradation of a speculation that
// completed but is being discarded without ever being awaited (see
// discardSpeculations); the tool's side effects are real regardless. Consumed speculations are NOT filed here; the
// wave executor files those after OnToolResult has had its say, so the
// two paths are mutually exclusive and cannot double-count.
//
// Non-blocking: a speculation still in flight has left no side effect to
// report yet, and blocking here would stall the retry.
func reportOrphanedSpeculation(ctx context.Context, sm *speculativeExec) {
	select {
	case <-sm.doneCh:
		if sm.err == nil {
			recordDegradation(ctx, sm.name, sm.degraded)
		}
	default:
	}
}

// discardSpeculations cancels every speculation no wave executor took and
// reports the degradation of those that already finished: their side
// effects are real whether or not anyone reads the result. Entries the
// wave executor awaited were removed by takeSpeculation, so nothing is
// reported twice. Idempotent.
func (st *iterationState) discardSpeculations(ctx context.Context) {
	st.specMu.Lock()
	for k, sm := range st.specMap {
		sm.cancel()
		reportOrphanedSpeculation(ctx, sm)
		delete(st.specMap, k)
	}
	st.specMu.Unlock()
}

// takeSpeculation removes and returns the speculation for id, handing its
// result to the caller; a later discardSpeculations will not touch it.
func (st *iterationState) takeSpeculation(id string) *speculativeExec {
	st.specMu.Lock()
	sm := st.specMap[id]
	delete(st.specMap, id)
	st.specMu.Unlock()
	return sm
}

// awaitSpeculative blocks until the speculative execution completes and
// returns its (result, structured, degraded, err). Safe to call from the wave
// executor after the LLM stream has closed; doneCh acts as the happens-before
// barrier. structured is non-nil only when the underlying tool returned a
// non-nil Result.Structured; degraded is non-nil only when the tool reported a
// partial success.
func awaitSpeculative(ctx context.Context, sm *speculativeExec) (string, any, *tools.Degradation, error) {
	select {
	case <-sm.doneCh:
		return sm.result, sm.structured, sm.degraded, sm.err
	case <-ctx.Done():
		return "", nil, nil, ctx.Err()
	}
}
