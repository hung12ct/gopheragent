package agent

import (
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

func callTurn(ids ...string) history.Message {
	m := history.Message{Role: "assistant"}
	for _, id := range ids {
		m.ToolCalls = append(m.ToolCalls, history.ToolCall{ID: id, Name: "t", Arguments: "{}"})
	}
	return m
}

func toolResult(id, content string) history.Message {
	return history.Message{Role: "tool", ToolCallID: id, Content: content}
}

func roles(msgs []history.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Role[:1])
	}
	return b.String()
}

// A tool message that answers no open call is rejected by the providers on
// every later request; the repair keeps its text as a user message placed
// after the turn's real results, so tool results stay contiguous.
func TestPatchDanglingToolCalls_StrayResults(t *testing.T) {
	tests := []struct {
		name      string
		in        []history.Message
		wantRoles string
	}{
		{"result with no call", []history.Message{{Role: "user", Content: "q"}, toolResult("x", "late")}, "uu"},
		{"duplicate result", []history.Message{callTurn("c1"), toolResult("c1", "a"), toolResult("c1", "again")}, "atu"},
		{"unknown id before the real result", []history.Message{callTurn("c1"), toolResult("zz", "stray"), toolResult("c1", "a")}, "atu"},
		{"stray plus dangling", []history.Message{callTurn("c1", "c2"), toolResult("zz", "stray"), toolResult("c1", "a")}, "attu"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := PatchDanglingToolCalls(tt.in)
			if got := roles(out); got != tt.wantRoles {
				t.Fatalf("roles = %q, want %q (%+v)", got, tt.wantRoles, out)
			}
			if needsToolRepair(out) {
				t.Fatalf("repaired history still needs repair: %+v", out)
			}
			last := out[len(out)-1]
			if last.ToolCallID != "" || !strings.Contains(last.Content, "has no open call") {
				t.Fatalf("stray not kept as user text: %+v", last)
			}
		})
	}
}

// The loop runs the repair on every turn: a healthy history must come back
// as the same slice with no allocation.
func TestPatchDanglingToolCalls_HealthyIsFree(t *testing.T) {
	msgs := []history.Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "q"},
		callTurn("c1", "c2"),
		toolResult("c1", "a"),
		toolResult("c2", "b"),
		{Role: "assistant", Content: "done"},
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = patchDanglingToolCalls(msgs) }); allocs != 0 {
		t.Fatalf("healthy repair check allocated %.0f times, want 0", allocs)
	}
	if out := patchDanglingToolCalls(msgs); &out[0] != &msgs[0] {
		t.Fatal("healthy history was copied")
	}
}
