package history

import (
	"context"
	"testing"
)

// compactionHeadHistory is a session whose first message is a compaction
// record (no system head), the shape that used to lose its summary.
func compactionHeadHistory() []Message {
	return []Message{
		{Role: "system", Content: "summary of earlier turns", Compaction: &Compaction{Summarized: 4}},
		{Role: "user", Content: "next question"},
	}
}

// checkCompactionHeadKept asserts History prepended the prompt and kept the
// compaction record intact.
func checkCompactionHeadKept(t *testing.T, got []Message, prompt string) {
	t.Helper()
	if len(got) != 3 {
		t.Fatalf("want 3 messages (prompt + record + user), got %d: %+v", len(got), got)
	}
	if got[0].Role != "system" || got[0].Content != prompt || got[0].Compaction != nil {
		t.Fatalf("want prepended system prompt, got %+v", got[0])
	}
	if got[1].Compaction == nil || got[1].Content != "summary of earlier turns" {
		t.Fatalf("compaction record was overwritten: %+v", got[1])
	}
}

func TestInMemHistory_KeepsCompactionHead(t *testing.T) {
	ctx := context.Background()
	sm := NewInMemSessionManager("PROMPT")
	if err := sm.SaveHistory(ctx, "s", compactionHeadHistory()); err != nil {
		t.Fatal(err)
	}
	got, err := sm.History(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	checkCompactionHeadKept(t, got, "PROMPT")
}

func TestFileHistory_KeepsCompactionHead(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sm, err := NewFileSessionManager(dir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	if err := sm.SaveHistory(ctx, "s", compactionHeadHistory()); err != nil {
		t.Fatal(err)
	}
	got, err := sm.History(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	checkCompactionHeadKept(t, got, "PROMPT")

	// Disk-load path: a fresh manager reads the file.
	fresh, err := NewFileSessionManager(dir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	got, err = fresh.History(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	checkCompactionHeadKept(t, got, "PROMPT")
}

// TestMySQLHistory_KeepsCompactionHead exercises the cache path, which needs
// no database. Prepending shifts indices, so the MessageStore persisted-count
// hint must be reset to force a full rewrite on the next save.
func TestMySQLHistory_KeepsCompactionHead(t *testing.T) {
	sm := &MySQLSessionManager{
		sessions:       map[string]*Session{"s": {Key: "s", Messages: compactionHeadHistory()}},
		behaviors:      map[string]string{},
		persistedCount: map[string]int{"s": 2},
		SystemPrompt:   "PROMPT",
		MessageStore:   newFakeMessageStore(),
	}
	got, err := sm.History(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	checkCompactionHeadKept(t, got, "PROMPT")
	if n := sm.persistedCount["s"]; n >= 0 {
		t.Fatalf("persisted-count hint = %d after prepend, want unknown (negative)", n)
	}
}

// TestHistory_OverwritesPlainSystemHead pins the unchanged path: a regular
// system head gets the current prompt in place, no prepend.
func TestHistory_OverwritesPlainSystemHead(t *testing.T) {
	ctx := context.Background()
	sm := NewInMemSessionManager("NEW")
	if err := sm.SaveHistory(ctx, "s", []Message{{Role: "system", Content: "OLD"}, {Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	got, err := sm.History(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Content != "NEW" {
		t.Fatalf("want system head overwritten in place, got %+v", got)
	}
}

func TestHistory_EmptyStoredSessionReadsAsPrompt(t *testing.T) {
	ctx := context.Background()
	file, err := NewFileSessionManager(t.TempDir(), "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	for _, sm := range []interface {
		SaveHistory(context.Context, string, []Message) error
		History(context.Context, string) ([]Message, error)
		Fork(context.Context, string, int) (string, error)
	}{NewInMemSessionManager("PROMPT"), file} {
		_ = sm.SaveHistory(ctx, "s", nil)
		fork, err := sm.Fork(ctx, "s", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"s", fork} {
			got, err := sm.History(ctx, key)
			if err != nil || len(got) != 1 || got[0].Role != "system" || got[0].Content != "PROMPT" {
				t.Fatalf("%T %q: got %+v, %v; want the prompt alone", sm, key, got, err)
			}
		}
	}
}
