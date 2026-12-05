package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// flakyProvider fails the first failBefore calls with a transient error,
// then returns a successful response.
type flakyProvider struct {
	mu         sync.Mutex
	failBefore int
	calls      int
	transient  error
	finalText  string
}

func (p *flakyProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	if n <= p.failBefore {
		return LLMResult{}, p.transient
	}
	ch <- Event(ContentEvent{Text: p.finalText})
	return LLMResult{Content: p.finalText}, nil
}

func TestRetry_OnAttemptFiresOncePerAttempt(t *testing.T) {
	transient := errors.New("rate limited")
	prov := &flakyProvider{failBefore: 2, transient: transient, finalText: "ok"}
	loop, _ := setup(prov)
	loop.Retry = &RetryConfig{
		MaxRetries: 5,
		BaseDelay:  1 * time.Millisecond,
		MaxDelay:   1 * time.Millisecond,
	}

	type sample struct {
		attempt   int
		err       error
		nextDelay time.Duration
	}
	var got []sample
	var mu sync.Mutex
	loop.Retry.OnAttempt = func(_ context.Context, attempt int, err error, nextDelay time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, sample{attempt: attempt, err: err, nextDelay: nextDelay})
	}

	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	// failBefore=2 → first call fails, then 2 retries (one of which succeeds
	// on the 3rd call). The hook fires before each retry — that's 2 fires.
	if len(got) != 2 {
		t.Fatalf("expected 2 attempt hooks, got %d: %+v", len(got), got)
	}
	if got[0].attempt != 1 || got[1].attempt != 2 {
		t.Fatalf("attempt numbers wrong: got %+v, want [1 2]", got)
	}
	for i, s := range got {
		if !errors.Is(s.err, transient) {
			t.Errorf("hook[%d].err: got %v, want transient", i, s.err)
		}
		if s.nextDelay <= 0 {
			t.Errorf("hook[%d].nextDelay should be > 0, got %v", i, s.nextDelay)
		}
	}
}

func TestRetry_OnAttemptNotFiredOnFirstSuccess(t *testing.T) {
	prov := &flakyProvider{failBefore: 0, finalText: "ok"}
	loop, _ := setup(prov)
	loop.Retry = &RetryConfig{MaxRetries: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}

	called := 0
	loop.Retry.OnAttempt = func(_ context.Context, _ int, _ error, _ time.Duration) {
		called++
	}

	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called != 0 {
		t.Fatalf("OnAttempt should not fire when the first call succeeds, fired %d times", called)
	}
}

func TestRetry_OnAttemptNilIsZeroCost(t *testing.T) {
	// Sanity check: leaving OnAttempt nil must not crash the retry loop.
	transient := errors.New("rate limited")
	prov := &flakyProvider{failBefore: 1, transient: transient, finalText: "ok"}
	loop, _ := setup(prov)
	loop.Retry = &RetryConfig{MaxRetries: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
	// loop.Retry.OnAttempt left nil

	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Compile-time check that history is wired through; the import is used by
// the flakyProvider receiver method.
var _ = history.Message{}

// truncatingProvider streams a partial answer and then reports it as
// truncated — the shape every provider returns when its output cap fires.
type truncatingProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *truncatingProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	ch <- Event(ContentEvent{Text: "partial"})
	return LLMResult{Content: "partial"}, &IncompleteResponseError{
		Provider: "test",
		Reason:   "max_tokens",
		Kind:     IncompleteTruncated,
	}
}

func TestRetry_TruncationAfterStreamedContentIsNotRetried(t *testing.T) {
	// Retrying would replay the whole answer into a stream the consumer has
	// already read, and pay for a second cap-sized generation to do it.
	prov := &truncatingProvider{}
	loop, _ := setup(prov)
	loop.Retry = &RetryConfig{MaxRetries: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}

	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err == nil {
		t.Fatal("a truncated response must surface as an error")
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if prov.calls != 1 {
		t.Fatalf("provider called %d times, want 1 (no retry after streamed content)", prov.calls)
	}
}

func TestIsRetryable_ProviderStopClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"cancelled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"generic provider error", errors.New("connection reset"), true},
		// A length cut depends on this response, not the request, so the
		// next attempt may well fit.
		{"truncated", ErrLLMTruncated, true},
		{"wrapped truncated", fmt.Errorf("gemini: %w", ErrLLMTruncated), true},
		// A policy stop is deterministic: every retry reproduces it.
		{"content blocked", ErrLLMContentBlocked, false},
		{"wrapped content blocked", fmt.Errorf("gemini: %w", ErrLLMContentBlocked), false},
		// A rejected key fails identically on every attempt.
		{"auth", fmt.Errorf("anthropic: %w: 401", ErrLLMAuth), false},
		{"context window", fmt.Errorf("anthropic: %w", ErrLLMContextWindow), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRetryable(tt.err); got != tt.want {
				t.Fatalf("isRetryable(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// delay must stay within [75%, 100%] of the capped exponential value and
// must not write to the config: one RetryConfig is shared by every run.
func TestRetryDelay_JitterBoundsAndNoMutation(t *testing.T) {
	r := &RetryConfig{MaxDelay: 3 * time.Second} // BaseDelay unset: default 500ms
	for attempt, want := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second} {
		for range 50 {
			if d := r.delay(attempt); d < want*3/4 || d > want {
				t.Fatalf("delay(%d) = %v, want within [%v, %v]", attempt, d, want*3/4, want)
			}
		}
	}
	if r.BaseDelay != 0 {
		t.Fatalf("delay mutated the shared config: BaseDelay = %v", r.BaseDelay)
	}
	if d := r.delay(200); d < 0 || d > r.MaxDelay {
		t.Fatalf("delay(200) = %v, want capped at %v", d, r.MaxDelay)
	}
}

// retryAfterErr is a provider status error carrying a Retry-After hint.
type retryAfterErr struct{ after time.Duration }

func (e retryAfterErr) Error() string             { return "429 rate limited" }
func (e retryAfterErr) RetryAfter() time.Duration { return e.after }

// A server's Retry-After wins over a shorter backoff, is found through
// wrapping, and never exceeds MaxDelay.
func TestRetryDelay_HonorsRetryAfter(t *testing.T) {
	r := &RetryConfig{BaseDelay: time.Millisecond, MaxDelay: 10 * time.Second}
	wrapped := fmt.Errorf("anthropic: %w", retryAfterErr{after: 3 * time.Second})
	if d := r.retryDelay(0, wrapped); d != 3*time.Second {
		t.Fatalf("delay = %v, want the 3s Retry-After", d)
	}
	if d := r.retryDelay(0, retryAfterErr{after: time.Hour}); d != r.MaxDelay {
		t.Fatalf("delay = %v, want Retry-After capped at %v", d, r.MaxDelay)
	}
	if d := r.retryDelay(0, retryAfterErr{}); d > time.Millisecond {
		t.Fatalf("delay = %v, want the backoff when Retry-After is absent", d)
	}

	p := &flakyProvider{failBefore: 1, transient: retryAfterErr{after: 20 * time.Millisecond}, finalText: "ok"}
	loop, _ := setup(p)
	var next time.Duration
	loop.Retry = &RetryConfig{MaxRetries: 1, BaseDelay: time.Millisecond, MaxDelay: time.Second,
		OnAttempt: func(_ context.Context, _ int, _ error, d time.Duration) { next = d }}
	if _, err := loop.RunIteration(context.Background(), "s", "hi"); err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	if next != 20*time.Millisecond {
		t.Fatalf("loop waited %v, want the provider's Retry-After", next)
	}
}
