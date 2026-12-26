package history

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newFileManager(t *testing.T, dir string) *FileSessionManager {
	t.Helper()
	sm, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	return sm
}

func writeSessionFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFileSessionManager_ReadsLegacyBareSession(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	writeSessionFile(t, filepath.Join(dir, "s.json"),
		`{"key":"s","messages":[{"role":"system","content":"old"},{"role":"user","content":"hi"}]}`)

	if metas, err := newFileManager(t, dir).Query(ctx, "", SessionQueryOpts{}); err != nil || len(metas) != 1 || metas[0].MessageCount != 2 {
		t.Fatalf("Query = %+v, %v; want one session of 2 messages", metas, err)
	}
	// A title written on a cold cache rewrites the file and keeps the messages.
	if err := newFileManager(t, dir).SetTitle(ctx, "s", "t"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}
	got, err := newFileManager(t, dir).History(ctx, "s")
	if err != nil || len(got) != 2 || got[1].Content != "hi" {
		t.Fatalf("History = %+v, %v; want the legacy messages", got, err)
	}
}

func TestFileSessionManager_CorruptFileIsNotOverwritten(t *testing.T) {
	ctx := context.Background()
	for name, content := range map[string]string{
		"truncated":     `{"session":{"key":"s","messages":[{"role":"user","content":"pre`,
		"not a session": `{"name":"package"}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "s.json")
			writeSessionFile(t, path, content)
			sm := newFileManager(t, dir)

			if _, err := sm.History(ctx, "s"); err == nil {
				t.Fatal("History: want an error")
			}
			_, forkErr := sm.Fork(ctx, "s", 1)
			_, tasksErr := sm.AsyncTasks(ctx, "s")
			for op, err := range map[string]error{
				"SaveHistory":    sm.SaveHistory(ctx, "s", []Message{{Role: "user", Content: "new"}}),
				"SaveAsyncTasks": sm.SaveAsyncTasks(ctx, "s", nil),
				"SetTitle":       sm.SetTitle(ctx, "s", "t"),
				"SoftDelete":     sm.SoftDelete(ctx, "s"),
				"Fork":           forkErr,
				"AsyncTasks":     tasksErr,
			} {
				if err == nil {
					t.Errorf("%s: want an error", op)
				}
			}
			if data, _ := os.ReadFile(path); string(data) != content {
				t.Fatalf("file was overwritten: %s", data)
			}
			if err := sm.Delete(ctx, "s"); err != nil {
				t.Fatalf("Delete must still work: %v", err)
			}
		})
	}
}

func TestFileSessionManager_RefusesKeysOutsideStorage(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	outside := filepath.Join(root, "secret.json")
	sm := newFileManager(t, dir)
	_ = sm.SaveHistory(ctx, "bob", []Message{{Role: "user", Content: "private"}})
	if err := os.Mkdir(filepath.Join(dir, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	stored := `{"session":{"key":"secret","messages":[{"role":"user","content":"private"}]}}`
	writeSessionFile(t, outside, stored)

	for _, key := range []string{"../secret", strings.TrimSuffix(outside, ".json"), "x/../bob", "./bob", "x//bob"} {
		cold := newFileManager(t, dir)
		if got, err := cold.History(ctx, key); err == nil {
			t.Errorf("History(%q) = %+v, want an error", key, got)
		}
		if err := cold.SaveHistory(ctx, key, nil); err == nil {
			t.Errorf("SaveHistory(%q): want an error", key)
		}
		if err := cold.Delete(ctx, key); err == nil {
			t.Errorf("Delete(%q): want an error", key)
		}
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != stored {
		t.Fatalf("file outside the storage was touched: %v", err)
	}
	// A nested key whose directory exists keeps working, as do odd names.
	for _, key := range []string{"x/ok", "a..b", "user:1", "bó"} {
		if err := sm.SaveHistory(ctx, key, []Message{{Role: "user", Content: "hi"}}); err != nil {
			t.Errorf("SaveHistory(%q): %v", key, err)
		}
	}
}

func TestFileSessionManager_CaseOnlyKeysDoNotShareAFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	_ = newFileManager(t, dir).SaveHistory(ctx, "Bob", []Message{{Role: "user", Content: "private"}})
	if _, err := os.Stat(filepath.Join(dir, "bob.json")); err != nil {
		t.Skip("case-sensitive file system")
	}
	sm := newFileManager(t, dir)
	if got, err := sm.History(ctx, "bob"); err == nil {
		t.Fatalf("History(bob) = %+v, want an error", got)
	}
	if err := sm.Delete(ctx, "bob"); err == nil {
		t.Fatal("Delete(bob) removed Bob's file")
	}
	if got, err := sm.History(ctx, "Bob"); err != nil || len(got) != 1 {
		t.Fatalf("History(Bob) = %+v, %v", got, err)
	}
}
