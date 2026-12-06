package agent

import (
	"context"
	"sync"
	"testing"
)

// speculatedCount feeds n ready events through a drainer for loop and returns
// how many speculations started, cancelling them afterwards.
func speculatedCount(t *testing.T, loop *AgentLoop, n int) int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &iterationState{
		sessionKey: "s1",
		streamChan: make(chan StreamEvent, n),
		specMap:    newSpeculativeMap(),
		specMu:     &sync.Mutex{},
		budget:     loop.toolCallBudgetFor(0),
	}
	d := newStreamDrainer(loop, st, ctx)
	for i := range n {
		d.maybeSpeculate(Event(ToolCallReadyEvent{ID: string(rune('a' + i)), Name: "blocker", ArgsJSON: `{}`}))
	}
	st.specMu.Lock()
	defer st.specMu.Unlock()
	return len(st.specMap)
}

// Calls past MaxToolCallsPerTurn are dropped by the loop, so they must
// never start speculatively: their side effects would have no reader.
func TestSpeculation_RespectsPerTurnCap(t *testing.T) {
	loop, _ := setup(&scriptProvider{}, &echoTool{name: "blocker"})
	loop.SpeculativeTools = true
	loop.MaxToolCallsPerTurn = 2
	loop.MaxParallelToolCalls = 0
	if got := speculatedCount(t, loop, 5); got != 2 {
		t.Fatalf("speculated %d calls, want 2 (MaxToolCallsPerTurn)", got)
	}
}

// Speculations in flight at once are bounded by MaxParallelToolCalls; the
// rest are left to the wave executor.
func TestSpeculation_RespectsParallelCap(t *testing.T) {
	tool := &ctxBlockingTool{name: "blocker", started: make(chan struct{})}
	loop, _ := setup(&scriptProvider{}, tool)
	loop.SpeculativeTools = true
	loop.MaxParallelToolCalls = 1
	if got := speculatedCount(t, loop, 3); got != 1 {
		t.Fatalf("speculated %d calls, want 1 (MaxParallelToolCalls)", got)
	}
}
