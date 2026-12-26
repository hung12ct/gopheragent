package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

func TestForkAtLastUser_BranchesBeforeLastUserTurn(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	ctx := t.Context()

	msgs, _ := sm.History(ctx, "parent")
	msgs = append(msgs,
		history.Message{Role: "user", Content: "first"},
		history.Message{Role: "assistant", Content: "answer 1"},
		history.Message{Role: "user", Content: "second — redo this"},
		history.Message{Role: "assistant", Content: "answer 2"},
	)
	sm.SaveHistory(ctx, "parent", msgs)

	newKey, err := ForkAtLastUser(ctx, sm, "parent")
	if err != nil {
		t.Fatalf("ForkAtLastUser: %v", err)
	}

	forked, _ := sm.History(ctx, newKey)
	// Expect [system, user "first", assistant "answer 1"] — everything before the second user turn.
	if len(forked) != 3 {
		t.Fatalf("expected 3 messages, got %d: %+v", len(forked), forked)
	}
	if forked[1].Content != "first" || forked[2].Content != "answer 1" {
		t.Fatalf("wrong prefix: %+v", forked)
	}
}

func TestForkAtLastUser_ErrorsWhenNoUserMessages(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	ctx := t.Context()

	// Session contains only the system message — no user turns to fork before.
	sm.SaveHistory(ctx, "empty", []history.Message{{Role: "system", Content: "sys"}})

	if _, err := ForkAtLastUser(ctx, sm, "empty"); err == nil {
		t.Fatal("expected error, got nil")
	} else if !strings.Contains(err.Error(), "no user messages") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestForkAtLastUser_StoreWithoutFork(t *testing.T) {
	ctx := context.Background()
	inner := history.NewInMemSessionManager("sys")
	sm := struct{ SessionManager }{inner} // hides Fork
	if _, ok := any(sm).(SessionForker); ok {
		t.Fatal("test store must not implement SessionForker")
	}
	seed := []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "one"},
		{Role: "assistant", Content: "first"},
		{Role: "user", Content: "two"},
		{Role: "assistant", Content: "second"},
	}
	if err := inner.SaveHistory(ctx, "parent", seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	key, err := ForkAtLastUser(ctx, sm, "parent")
	if err != nil || key == "parent" {
		t.Fatalf("ForkAtLastUser = %q, %v", key, err)
	}
	got, _ := inner.History(ctx, key)
	if len(got) != 3 || got[2].Content != "first" {
		t.Fatalf("fork = %+v, want everything before the last user message", got)
	}
	if src, _ := inner.History(ctx, "parent"); len(src) != len(seed) {
		t.Fatalf("fork changed its source: %d messages", len(src))
	}
}

// History puts the prompt in front of a leading compaction record, so the
// index it yields is one past the stored one.
func TestForkAtLastUser_CompactionHead(t *testing.T) {
	ctx := context.Background()
	file, err := history.NewFileSessionManager(t.TempDir(), "sys")
	if err != nil {
		t.Fatal(err)
	}
	for _, sm := range []SessionManager{history.NewInMemSessionManager("sys"), file} {
		if err := sm.SaveHistory(ctx, "s", []history.Message{
			{Role: "system", Content: "summary", Compaction: &history.Compaction{Summarized: 4}},
			{Role: "user", Content: "a"},
			{Role: "assistant", Content: "b"},
			{Role: "user", Content: "c"},
		}); err != nil {
			t.Fatal(err)
		}
		fork, err := ForkAtLastUser(ctx, sm, "s")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := sm.History(ctx, fork)
		if len(got) != 4 || got[1].Compaction == nil || got[3].Content != "b" {
			t.Fatalf("%T: fork = %+v, want prompt, record, a, b", sm, got)
		}
	}
}
