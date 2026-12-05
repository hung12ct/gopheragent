package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// chatHistory builds a system message followed by n user/assistant pairs.
func chatHistory(pairs int) []history.Message {
	msgs := []history.Message{{Role: "system", Content: "sys"}}
	for i := range pairs {
		msgs = append(msgs,
			history.Message{Role: "user", Content: fmt.Sprintf("user message %d", i)},
			history.Message{Role: "assistant", Content: fmt.Sprintf("assistant reply %d", i)},
		)
	}
	return msgs
}

func TestHistoryWindowStart_DisabledOrUnderCapDropsNothing(t *testing.T) {
	msgs := chatHistory(3) // 1 system + 6 conversation
	for _, window := range []int{0, -1, 6, 100} {
		if c := historyWindowCut(msgs, window); c.start != 1 || c.sys != 1 || c.turn != -1 {
			t.Fatalf("window %d: cut = %+v, want nothing dropped", window, c)
		}
	}
}

func TestHistoryWindowStart_StepsAndStaysOnUserBoundary(t *testing.T) {
	const window = 8
	prev := -1
	moves := 0
	for pairs := 5; pairs <= 40; pairs++ {
		msgs := chatHistory(pairs)
		c := historyWindowCut(msgs, window)
		start, sys := c.start, c.sys
		if msgs[start].Role != "user" {
			t.Fatalf("pairs %d: window starts at a %s message", pairs, msgs[start].Role)
		}
		if kept := len(msgs) - start; kept < window/2 || kept > window {
			t.Fatalf("pairs %d: kept %d messages, want %d..%d", pairs, kept, window/2, window)
		}
		if sys != 1 {
			t.Fatalf("pairs %d: sys = %d, want 1", pairs, sys)
		}
		if start != prev {
			moves++
			prev = start
		}
	}
	// 72 added messages with a step of window/2 = 4: the cut moves about
	// once per 4 messages, never once per turn-sized increment of 2.
	if moves > 72/4+1 {
		t.Fatalf("window start moved %d times; a stepped cut should move at most %d", moves, 72/4+1)
	}
}

func TestHistoryWindowStart_NeverOrphansToolResults(t *testing.T) {
	msgs := []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "q1"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "t"}}},
		{Role: "tool", ToolCallID: "c1", Content: "r1"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c2", Name: "t"}}},
		{Role: "tool", ToolCallID: "c2", Content: "r2"},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "q2"},
		{Role: "assistant", Content: "a2"},
	}
	if c := historyWindowCut(msgs, 2); c.start != 7 || c.turn != -1 {
		t.Fatalf("cut = %+v, want start 7 (the last user message), no splice", c)
	}
	// One turn longer than the window: the cut moves to the round that
	// opens after a complete tool result, and the turn's user message is
	// spliced back in front of it.
	c := historyWindowCut(msgs[:7], 2)
	if c.start != 4 || c.turn != 1 {
		t.Fatalf("mid-turn cut = %+v, want start 4 (second round) splicing user 1", c)
	}
	got := applyHistoryWindow(msgs[:7], c)
	if len(got) != 5 || got[1].Content != "q1" || got[2].ToolCalls[0].ID != "c2" || needsToolRepair(got) {
		t.Fatalf("windowed request = %+v, want sys, q1, then the c2 round whole", got)
	}
}

// The main agent workload is one task followed by many tool rounds: a
// single turn. The window must bound it, open with the task, keep every
// call paired with its result, and move in window/2 steps.
func TestHistoryWindow_BoundsLongToolLoop(t *testing.T) {
	stored := []history.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "task"}}
	const window = 10
	prevStart, moves := -1, 0
	for r := range 60 {
		id := fmt.Sprintf("c%d", r)
		stored = append(stored,
			history.Message{Role: "assistant", ToolCalls: []history.ToolCall{{ID: id, Name: "t"}}},
			history.Message{Role: "tool", ToolCallID: id, Content: "ok"})
		d := deriveRequestMessages(stored, requestPolicy{historyWindow: window})
		conv := conversationOf(d.messages)
		if conv[0].Content != "task" {
			t.Fatalf("round %d: request opens with %+v, want the task", r, conv[0])
		}
		if len(conv) > window+1 {
			t.Fatalf("round %d: request carries %d conversation messages, want <= %d", r, len(conv), window+1)
		}
		if needsToolRepair(d.messages) {
			t.Fatalf("round %d: window split a call from its result", r)
		}
		if err := derivationReproduces(stored, requestPolicy{historyWindow: window}, d.messages); err != nil {
			t.Fatalf("round %d: %v", r, err)
		}
		if d.windowStart != prevStart {
			moves++
			prevStart = d.windowStart
		}
	}
	if moves > 120/(window/2)+2 {
		t.Fatalf("window start moved %d times; a stepped cut should move about every %d messages", moves, window/2)
	}

	// A ref past the splice maps back onto stored history.
	stored[len(stored)-5].Content = strings.Repeat("x", softTrimThreshold+100)
	d := deriveRequestMessages(stored, requestPolicy{historyWindow: window})
	if len(d.changes) != 1 || d.changes[0].Index != len(stored)-5 {
		t.Fatalf("changes = %+v, want one ref at stored index %d", d.changes, len(stored)-5)
	}
	if d.windowDropped != len(stored)-len(d.messages) {
		t.Fatalf("windowDropped = %d, want %d", d.windowDropped, len(stored)-len(d.messages))
	}
}

func TestDeriveRequestMessages_WindowKeepsSystemAndRebasesRefs(t *testing.T) {
	stored := chatHistory(10)
	// A long tool result after the cut, outside the protected tail.
	stored = append(stored,
		history.Message{Role: "user", Content: "fetch"},
		history.Message{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "t"}}},
		history.Message{Role: "tool", ToolCallID: "c1", Content: strings.Repeat("x", softTrimThreshold+100)},
		history.Message{Role: "assistant", Content: "done"},
		history.Message{Role: "user", Content: "thanks"},
		history.Message{Role: "assistant", Content: "np"},
	)
	toolIdx := len(stored) - 4
	before := append([]history.Message(nil), stored...)

	d := deriveRequestMessages(stored, requestPolicy{historyWindow: 8})

	if d.messages[0].Role != "system" {
		t.Fatalf("leading system message dropped: %+v", d.messages[0])
	}
	if d.windowDropped == 0 || d.windowStart-d.windowDropped != 1 {
		t.Fatalf("window start=%d dropped=%d, want a cut right after the system message", d.windowStart, d.windowDropped)
	}
	if got := len(d.messages); got != len(stored)-d.windowDropped {
		t.Fatalf("request carries %d messages, want %d", got, len(stored)-d.windowDropped)
	}
	if len(d.changes) != 1 || d.changes[0].Index != toolIdx {
		t.Fatalf("changes = %+v, want one ref at stored index %d", d.changes, toolIdx)
	}
	for i := range before {
		if err := sameMessage(before[i], stored[i]); err != nil {
			t.Fatalf("stored message %d mutated: %v", i, err)
		}
	}
	if err := derivationReproduces(stored, requestPolicy{historyWindow: 8}, d.messages); err != nil {
		t.Fatalf("windowed request does not reproduce: %v", err)
	}
}

func TestEnforceTokenBudget_WindowCutAloneEmitsTrace(t *testing.T) {
	al := &AgentLoop{HistoryWindow: 4}
	ch := make(chan StreamEvent, 4)
	al.enforceTokenBudget(context.Background(), "s", ch, 0, chatHistory(10))

	traces := collectTrace(ch)
	if len(traces) != 1 {
		t.Fatalf("want 1 trace for a window cut, got %d", len(traces))
	}
	tr := traces[0]
	if tr.WindowDropped == 0 || len(tr.Changes) != 0 {
		t.Fatalf("trace = %+v, want a window cut with no rewrites", tr)
	}
	if tr.EstTokensAfter >= tr.EstTokensBefore {
		t.Fatalf("totals should shrink, got before=%d after=%d", tr.EstTokensBefore, tr.EstTokensAfter)
	}
}

func TestHistoryWindow_RequestOnlyStoredHistoryKept(t *testing.T) {
	provider := &capturingProvider{}
	loop, sm := setup(provider)
	loop.HistoryWindow = 6
	seed := chatHistory(20)
	sm.SaveHistory(context.Background(), "s1", seed)

	if _, err := loop.RunIteration(context.Background(), "s1", "latest question"); err != nil {
		t.Fatalf("RunIteration: %v", err)
	}

	if len(provider.seenMsgs) != 1 {
		t.Fatalf("want 1 provider call, got %d", len(provider.seenMsgs))
	}
	conv := conversationOf(provider.seenMsgs[0])
	if len(conv) > 6 || conv[0].Role != "user" {
		t.Fatalf("request carries %d conversation messages starting with %s, want <= 6 starting with user", len(conv), conv[0].Role)
	}
	if last := conv[len(conv)-1]; last.Content != "latest question" {
		t.Fatalf("latest user message missing from request, last = %+v", last)
	}
	stored, _ := sm.History(context.Background(), "s1")
	if want := len(seed) + 2; len(stored) != want {
		t.Fatalf("stored history has %d messages, want %d (window must not persist)", len(stored), want)
	}
}

// A standing instruction in the range the window drops stays in the
// request, right after the system prompt, and refs map back to it.
func TestHistoryWindow_KeepsStandingInstructions(t *testing.T) {
	note := history.Message{Role: "system", Content: "Answer in English from now on."}
	stored := slices.Insert(chatHistory(10), 4, note) // dropped by a window of 4
	p := requestPolicy{historyWindow: 4}
	d := deriveRequestMessages(stored, p)
	got := d.messages
	if leadingSystem(got) != 2 || got[1].Content != note.Content || got[2].Role != "user" {
		t.Fatalf("request head = %+v, want the prompt, then the note, then the kept turns", got[:3])
	}
	if kept := len(got) - 2; d.windowDropped != len(stored)-2-kept {
		t.Fatalf("windowDropped = %d, want the dropped conversation only", d.windowDropped)
	}
	if err := derivationReproduces(stored, p, got); err != nil {
		t.Fatalf("derivation must reproduce: %v", err)
	}

	c := historyWindowCut(stored, 4)
	refs := []ContextRef{{Index: 1}, {Index: 2}}
	rebaseRefs(refs, requestView{msgs: stored, head: c.sys, record: -1}, c)
	if refs[0].Index != 4 || refs[1].Index != c.start {
		t.Fatalf("refs = %+v, want the note at 4 and the first kept message at %d", refs, c.start)
	}
}
