package history

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestFileSessionManager_Fork_PersistsCopy(t *testing.T) {
	dir := t.TempDir()
	sm, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	ctx := context.Background()

	msgs, _ := sm.History(ctx, "parent")
	msgs = append(msgs,
		Message{Role: "user", Content: "a"},
		Message{Role: "assistant", Content: "A"},
		Message{Role: "user", Content: "b"},
	)
	if err := sm.SaveHistory(ctx, "parent", msgs); err != nil {
		t.Fatalf("SaveHistory parent: %v", err)
	}

	newKey, err := sm.Fork(ctx, "parent", 3) // keep [system, user "a", assistant "A"]
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}

	// Verify the forked JSON file exists on disk.
	if _, err := os.Stat(dir + "/" + newKey + ".json"); err != nil {
		t.Fatalf("forked session file missing: %v", err)
	}

	// Drop the cache and reload from disk to prove persistence.
	sm2, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	reloaded, _ := sm2.History(ctx, newKey)
	if len(reloaded) != 3 {
		t.Fatalf("expected 3 persisted messages, got %d", len(reloaded))
	}
	if reloaded[1].Content != "a" || reloaded[2].Content != "A" {
		t.Fatalf("persisted prefix corrupted: %+v", reloaded)
	}

	// The parent must still have all four messages.
	parent, _ := sm2.History(ctx, "parent")
	if len(parent) != 4 {
		t.Fatalf("parent tampered: expected 4 messages, got %d", len(parent))
	}
}

func TestFileSessionManager_Fork_RejectsMissingSource(t *testing.T) {
	sm, err := NewFileSessionManager(t.TempDir(), "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	if _, err := sm.Fork(context.Background(), "unknown", 1); err == nil {
		t.Fatal("expected error for missing source session")
	} else if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFileSessionManager_SetTitle_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	sm, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	ctx := context.Background()

	if err := sm.SaveHistory(ctx, "s1", []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hi"},
	}); err != nil {
		t.Fatalf("SaveHistory: %v", err)
	}
	if err := sm.SetTitle(ctx, "s1", "Customer revenue audit"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}

	// Re-open from disk to prove the title persists in the sidecar.
	sm2, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	got, _ := sm2.Query(ctx, "", SessionQueryOpts{})
	if len(got) != 1 {
		t.Fatalf("expected 1 session, got %d", len(got))
	}
	if got[0].Title != "Customer revenue audit" {
		t.Fatalf("title not persisted, got %q", got[0].Title)
	}

	// Empty title clears the sidecar entry.
	if err := sm2.SetTitle(ctx, "s1", ""); err != nil {
		t.Fatalf("SetTitle clear: %v", err)
	}
	sm3, _ := NewFileSessionManager(dir, "sys")
	got, _ = sm3.Query(ctx, "", SessionQueryOpts{})
	if len(got) != 1 || got[0].Title != "" {
		t.Fatalf("empty SetTitle did not clear, got %+v", got)
	}
}

func TestFileSessionManager_FinishAsyncTaskUpdateOnly(t *testing.T) {
	ctx := context.Background()
	sm, err := NewFileSessionManager(t.TempDir(), "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	done := AsyncTask{TaskID: "t1", Status: "success", Result: "r"}

	if ok, err := sm.FinishAsyncTask(ctx, "s", done); ok || err != nil {
		t.Fatalf("unknown session: got (%v, %v), want (false, nil)", ok, err)
	}
	_ = sm.SaveAsyncTasks(ctx, "s", map[string]AsyncTask{"t1": {TaskID: "t1", Status: "running"}})
	if ok, err := sm.FinishAsyncTask(ctx, "s", done); !ok || err != nil {
		t.Fatalf("held task: got (%v, %v), want (true, nil)", ok, err)
	}
	if tasks, _ := sm.AsyncTasks(ctx, "s"); tasks["t1"] != done {
		t.Fatalf("task not updated: %+v", tasks["t1"])
	}
	_ = sm.Delete(ctx, "s")
	if ok, _ := sm.FinishAsyncTask(ctx, "s", done); ok {
		t.Fatal("finish after delete reported success")
	}
}

// After a save racing a delete, the file must exist exactly when the
// session is still cached; a save whose snapshot predates the delete must
// not write the file back after it.
func TestFileSessionManager_DeleteRacingSaveLeavesNoFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sm, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	msgs := []Message{{Role: "user", Content: "hi"}}
	for i := 0; i < 300; i++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = sm.SaveHistory(ctx, "k", msgs) }()
		go func() { defer wg.Done(); _ = sm.Delete(ctx, "k") }()
		wg.Wait()

		sm.mu.RLock()
		_, cached := sm.sessions["k"]
		sm.mu.RUnlock()
		_, statErr := os.Stat(filepath.Join(dir, "k.json"))
		if onDisk := statErr == nil; onDisk != cached {
			t.Fatalf("round %d: file on disk=%v but cached=%v", i, onDisk, cached)
		}
		_ = sm.Delete(ctx, "k")
	}
}

func TestFileSessionManager_AsyncTasksSurviveRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func() *FileSessionManager {
		sm, err := NewFileSessionManager(dir, "sys")
		if err != nil {
			t.Fatalf("NewFileSessionManager: %v", err)
		}
		return sm
	}

	first := open()
	_ = first.SaveHistory(ctx, "s", []Message{{Role: "user", Content: "hi"}})
	_ = first.SetTitle(ctx, "s", "chat")
	_ = first.SaveAsyncTasks(ctx, "s", map[string]AsyncTask{"t1": {TaskID: "t1", Status: "running"}})

	// A fresh instance finishes the task without reading the session first.
	done := AsyncTask{TaskID: "t1", Status: "success", Result: "r"}
	if ok, err := open().FinishAsyncTask(ctx, "s", done); !ok || err != nil {
		t.Fatalf("FinishAsyncTask after restart: got (%v, %v), want (true, nil)", ok, err)
	}

	third := open()
	if tasks, _ := third.AsyncTasks(ctx, "s"); tasks["t1"] != done {
		t.Fatalf("finished task not on disk: %+v", tasks)
	}
	// A write on a cold cache keeps the stored history and title.
	_ = third.SaveAsyncTasks(ctx, "s", map[string]AsyncTask{"t2": {TaskID: "t2", Status: "running"}})
	fourth := open()
	hist, _ := fourth.History(ctx, "s")
	if len(hist) == 0 || hist[len(hist)-1].Content != "hi" {
		t.Fatalf("cold SaveAsyncTasks wiped the history: %+v", hist)
	}
	if meta, err := fourth.readMetaFromDisk("s"); err != nil || meta.Title != "chat" {
		t.Fatalf("cold SaveAsyncTasks wiped the title: %+v %v", meta, err)
	}
}

// A cold History load racing the first write on a fresh instance must not
// put the older file contents back over what the write cached.
func TestFileSessionManager_ColdLoadKeepsConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	seed, err := NewFileSessionManager(dir, "sys")
	if err != nil {
		t.Fatalf("NewFileSessionManager: %v", err)
	}
	_ = seed.SaveHistory(ctx, "k", []Message{{Role: "user", Content: "old"}})

	for i := 0; i < 300; i++ {
		sm, _ := NewFileSessionManager(dir, "sys")
		want := []Message{{Role: "user", Content: fmt.Sprintf("new-%d", i)}}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = sm.History(ctx, "k") }()
		go func() { defer wg.Done(); _ = sm.SaveHistory(ctx, "k", want) }()
		wg.Wait()

		hist, _ := sm.History(ctx, "k")
		if got := hist[len(hist)-1].Content; got != want[0].Content {
			t.Fatalf("round %d: cache holds %q, want %q", i, got, want[0].Content)
		}
	}
}

// A cold load racing a Delete must not leave the deleted session cached,
// where the next write would bring its file back.
func TestFileSessionManager_ColdLoadRacingDeleteDoesNotResurrect(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for i := 0; i < 300; i++ {
		seed, _ := NewFileSessionManager(dir, "sys")
		_ = seed.SaveHistory(ctx, "k", []Message{{Role: "user", Content: "old"}})

		sm, _ := NewFileSessionManager(dir, "sys")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = sm.History(ctx, "k") }()
		go func() { defer wg.Done(); _ = sm.Delete(ctx, "k") }()
		wg.Wait()

		sm.mu.RLock()
		_, cached := sm.sessions["k"]
		sm.mu.RUnlock()
		if _, err := os.Stat(filepath.Join(dir, "k.json")); cached && err != nil {
			t.Fatalf("round %d: deleted session is cached again", i)
		}
	}
}
