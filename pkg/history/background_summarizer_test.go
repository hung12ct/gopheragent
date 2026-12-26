package history

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// summaryCall is one request a gatedSummarizer is holding.
type summaryCall struct {
	msgs     []Message
	previous string
	reply    chan summaryReply
}

type summaryReply struct {
	text string
	err  error
}

// gatedSummarizer hands every call to the test, which decides when and how
// it ends.
type gatedSummarizer chan summaryCall

func (g gatedSummarizer) SummarizeBehaviors(_ context.Context, msgs []Message, previous string) (string, error) {
	call := summaryCall{msgs: msgs, previous: previous, reply: make(chan summaryReply)}
	g <- call
	r := <-call.reply
	return r.text, r.err
}

func (g gatedSummarizer) next(t *testing.T) summaryCall {
	t.Helper()
	select {
	case c := <-g:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no summary started")
		return summaryCall{}
	}
}

func (g gatedSummarizer) none(t *testing.T) {
	t.Helper()
	select {
	case c := <-g:
		t.Fatalf("unexpected summary of %d messages", len(c.msgs))
	case <-time.After(50 * time.Millisecond):
	}
}

func nMessages(n int) []Message {
	msgs := make([]Message, n)
	for i := range msgs {
		msgs[i] = Message{Role: "user", Content: fmt.Sprint(i)}
	}
	return msgs
}

type summarizingStore interface {
	SaveHistory(context.Context, string, []Message) error
	History(context.Context, string) ([]Message, error)
	Delete(context.Context, string) error
	UpdateBehaviorSummary(string, string) error
}

func promptOf(t *testing.T, sm summarizingStore, key string) string {
	t.Helper()
	msgs, err := sm.History(context.Background(), key)
	if err != nil || len(msgs) == 0 || msgs[0].Role != "system" {
		t.Fatalf("History(%q) = %+v, %v", key, msgs, err)
	}
	return msgs[0].Content
}

// waitIdle waits until no summary is running or being written.
func waitIdle(t *testing.T, sm summarizingStore) {
	t.Helper()
	running := func() int {
		switch sm := sm.(type) {
		case *InMemSessionManager:
			sm.mu.Lock()
			defer sm.mu.Unlock()
			return len(sm.summaries)
		case *FileSessionManager:
			sm.mu.Lock()
			defer sm.mu.Unlock()
			return len(sm.summaries)
		case *MySQLSessionManager:
			sm.mu.Lock()
			defer sm.mu.Unlock()
			return len(sm.summaries)
		}
		return 0
	}
	for range 1000 {
		if running() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("a summary never ended")
}

// waitPrompt waits for profile in the prompt, and for its summary to end.
func waitPrompt(t *testing.T, sm summarizingStore, key, profile string) {
	t.Helper()
	want := composeSystemPrompt("sys", "", profile)
	var got string
	for range 500 {
		if got = promptOf(t, sm, key); got == want {
			waitIdle(t, sm)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("prompt of %q = %q, want %q", key, got, want)
}

// eachSummarizingStore runs f against every backend; reopen returns a
// manager over the same storage, as after a restart (nil when there is none).
func eachSummarizingStore(t *testing.T, f func(t *testing.T, g gatedSummarizer, sm summarizingStore, reopen func() summarizingStore)) {
	t.Run("inmem", func(t *testing.T) {
		g := make(gatedSummarizer)
		sm := NewInMemSessionManager("sys")
		sm.SummaryProvider = g
		f(t, g, sm, nil)
	})
	t.Run("file", func(t *testing.T) {
		g := make(gatedSummarizer)
		dir := t.TempDir()
		open := func() summarizingStore {
			sm := newFileManager(t, dir)
			sm.SummaryProvider = g
			t.Cleanup(func() { waitIdle(t, sm) }) // before TempDir's: a summary may still be writing
			return sm
		}
		f(t, g, open(), open)
	})
	if os.Getenv(mysqlTestDSNEnv) == "" {
		return
	}
	t.Run("mysql", func(t *testing.T) {
		g := make(gatedSummarizer)
		db, table := mysqlTestDB(t)
		open := func() summarizingStore {
			sm := newTestMySQLManager(t, db, table)
			sm.SummaryProvider = g
			return sm
		}
		f(t, g, open(), open)
	})
}

func withPrompt(msgs []Message) []Message {
	return append([]Message{{Role: "system", Content: "sys"}}, msgs...)
}

func TestSummary_OneAtATimeAndPersisted(t *testing.T) {
	ctx := context.Background()
	eachSummarizingStore(t, func(t *testing.T, g gatedSummarizer, sm summarizingStore, reopen func() summarizingStore) {
		save := func(sm summarizingStore, n int) {
			t.Helper()
			if err := sm.SaveHistory(ctx, "s", withPrompt(nMessages(n-1))); err != nil {
				t.Fatalf("SaveHistory: %v", err)
			}
		}
		save(sm, 150)
		first := g.next(t)
		if len(first.msgs) != backgroundSumMaxMessages {
			t.Fatalf("first summary reads %d messages, want the newest %d", len(first.msgs), backgroundSumMaxMessages)
		}
		save(sm, 170) // enough for another, but one is running
		g.none(t)
		first.reply <- summaryReply{text: "one"}
		waitPrompt(t, sm, "s", "one")

		save(sm, 171)
		second := g.next(t)
		if second.previous != "one" || len(second.msgs) != 21 {
			t.Fatalf("second summary: previous %q, %d messages; want \"one\", 21", second.previous, len(second.msgs))
		}
		second.reply <- summaryReply{text: "two"}
		waitPrompt(t, sm, "s", "two")

		if reopen == nil {
			return
		}
		fresh := reopen()
		waitPrompt(t, fresh, "s", "two")
		save(fresh, 175) // 4 new messages: the count survived the restart
		g.none(t)
	})
}

func TestSummary_FailureKeepsProfile(t *testing.T) {
	ctx := context.Background()
	eachSummarizingStore(t, func(t *testing.T, g gatedSummarizer, sm summarizingStore, _ func() summarizingStore) {
		_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(5)))
		if err := sm.UpdateBehaviorSummary("s", "old"); err != nil {
			t.Fatal(err)
		}
		for i, r := range []summaryReply{{text: "  "}, {err: errors.New("down")}} {
			n := 20 * (i + 1)
			_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(n)))
			g.next(t).reply <- r
			waitIdle(t, sm)
			_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(n+1)))
			g.none(t) // not again on the next save
			waitPrompt(t, sm, "s", "old")
		}
	})
}

func TestSummary_FinishedAfterDeleteIsDropped(t *testing.T) {
	ctx := context.Background()
	eachSummarizingStore(t, func(t *testing.T, g gatedSummarizer, sm summarizingStore, _ func() summarizingStore) {
		_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(30)))
		call := g.next(t)
		if err := sm.Delete(ctx, "s"); err != nil {
			t.Fatal(err)
		}
		// The key is in use again before the old summary arrives.
		_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(1)))
		call.reply <- summaryReply{text: "the deleted user's profile"}
		time.Sleep(50 * time.Millisecond)
		if got := promptOf(t, sm, "s"); got != "sys" {
			t.Fatalf("prompt = %q, want no profile", got)
		}
		if err := sm.UpdateBehaviorSummary("gone", "x"); err != nil {
			t.Fatal(err)
		}
		if got := promptOf(t, sm, "gone"); got != "sys" {
			t.Fatalf("profile stored for a session that does not exist: %q", got)
		}
	})
}

// A cut history counts from where it was cut.
func TestSummary_ResumesAfterHistoryShrinks(t *testing.T) {
	ctx := context.Background()
	eachSummarizingStore(t, func(t *testing.T, g gatedSummarizer, sm summarizingStore, _ func() summarizingStore) {
		_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(99)))
		g.next(t).reply <- summaryReply{text: "p"}
		waitPrompt(t, sm, "s", "p")
		_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(14))) // compacted
		_ = sm.SaveHistory(ctx, "s", withPrompt(nMessages(25)))
		call := g.next(t)
		if len(call.msgs) != 11 {
			t.Fatalf("summary reads %d messages, want the 11 new ones", len(call.msgs))
		}
		call.reply <- summaryReply{text: "q"}
		waitPrompt(t, sm, "s", "q")
	})
}
