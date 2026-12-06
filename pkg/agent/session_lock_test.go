package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// gateProvider answers with the last user message, holding its first call
// until release is closed so a second run can start while the first is mid-LLM.
type gateProvider struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *gateProvider) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	first := false
	p.once.Do(func() { first = true })
	if first {
		close(p.started)
		<-p.release
	}
	answer := "re:" + msgs[len(msgs)-1].Content
	ch <- Event(ContentEvent{Text: answer})
	return LLMResult{Content: answer}, nil
}

// Two runs on one key must not lose a turn: without serialization the
// second run loads the history before the first saves its answer, and its
// save drops that answer.
func TestSessionLock_ConcurrentRunsKeepBothTurns(t *testing.T) {
	p := &gateProvider{started: make(chan struct{}), release: make(chan struct{})}
	loop, sm := setup(p)
	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = loop.RunIteration(ctx, "s1", "a") }()
	<-p.started
	go func() { defer wg.Done(); _, _ = loop.RunIteration(ctx, "s1", "b") }()
	time.Sleep(20 * time.Millisecond) // let the second run reach the lock
	close(p.release)
	wg.Wait()

	msgs, _ := sm.History(ctx, "s1")
	var got []string
	for _, m := range msgs[1:] {
		got = append(got, m.Role+":"+m.Content)
	}
	want := []string{"user:a", "assistant:re:a", "user:b", "assistant:re:b"}
	if len(got) != len(want) {
		t.Fatalf("history = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("history = %v, want %v", got, want)
		}
	}
}

// A waiter whose ctx ends gives up with the ctx error, and the entry is
// dropped once nobody holds or waits on the key.
func TestSessionLocks_CancelledWaiterAndCleanup(t *testing.T) {
	var s sessionLocks
	held, err := s.lock(context.Background(), "k")
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.lock(ctx, "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter err = %v, want DeadlineExceeded", err)
	}
	s.unlock("k", held)
	if n := len(s.m); n != 0 {
		t.Fatalf("lock map holds %d entries after release, want 0", n)
	}
}

// Continue checks its precondition again once it holds the lock: a Run in
// flight may have answered the turn while Continue waited.
func TestContinue_RechecksUnderLock(t *testing.T) {
	provider := &scriptProvider{turns: []LLMResult{{Content: "should not run"}}}
	loop, sm := setup(provider)
	ctx := context.Background()
	open := []history.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "q"}}
	sm.SaveHistory(ctx, "s1", open)

	l, err := loop.runLocks.lock(ctx, "s1") // a Run in flight
	if err != nil {
		t.Fatal(err)
	}
	seq, err := loop.Continue(ctx, "s1")
	if err != nil {
		t.Fatalf("Continue: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		var gotErr error
		for ev := range seq {
			if p, ok := ev.Payload.(ErrorEvent); ok {
				gotErr = p.Err
			}
		}
		done <- gotErr
	}()
	sm.SaveHistory(ctx, "s1", append(open, history.Message{Role: "assistant", Content: "answered"}))
	loop.runLocks.unlock("s1", l)

	if err := <-done; !errors.Is(err, ErrNothingToContinue) {
		t.Fatalf("err = %v, want ErrNothingToContinue", err)
	}
	if provider.idx != 0 {
		t.Fatal("Continue called the LLM on an answered turn")
	}
}
