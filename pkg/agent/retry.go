package agent

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
)

// RetryAttemptHook fires once per retry attempt, right before the
// exponential-backoff wait. attempt is 1-indexed (first retry = 1). err
// is the failure that triggered the retry. nextDelay is how long the
// loop will sleep before the next call. The hook runs synchronously on
// the loop goroutine — keep it cheap (log line, metric increment, span
// event). Adopters use it to answer "is the run slow because of retries
// or one slow call?" without parsing thought events.
type RetryAttemptHook func(ctx context.Context, attempt int, err error, nextDelay time.Duration)

// RetryConfig controls exponential-backoff retry behaviour for LLM calls.
// Only transient errors are retried; context cancellation / deadline errors are not.
// Retry is silently skipped if any "content" event has already been streamed to the
// client — partial responses cannot be rewound.
//
// When the failure carries the server's Retry-After hint (an error in its
// chain has a `RetryAfter() time.Duration` method), the wait is the longer
// of the backoff and that hint, still capped at MaxDelay. A custom provider
// opts in by giving its status error that method.
type RetryConfig struct {
	// MaxRetries is the maximum number of additional attempts after the first failure.
	// 0 disables retries (default).
	MaxRetries int

	// BaseDelay is the initial wait before the first retry (default: 500ms).
	BaseDelay time.Duration

	// MaxDelay caps the exponential growth (default: 30s).
	MaxDelay time.Duration

	// OnAttempt, when non-nil, fires once per retry attempt with the
	// structured (attempt, err, nextDelay) tuple. See RetryAttemptHook.
	OnAttempt RetryAttemptHook
}

// DefaultRetryConfig returns a sensible default: 3 retries, 500ms base, 30s cap.
func DefaultRetryConfig() *RetryConfig {
	return &RetryConfig{
		MaxRetries: 3,
		BaseDelay:  500 * time.Millisecond,
		MaxDelay:   30 * time.Second,
	}
}

// delay returns the backoff duration for the given attempt index (0-based):
// BaseDelay doubled per attempt, capped at MaxDelay, minus up to 25% random
// jitter so sessions that failed on the same provider hiccup do not retry
// in lockstep. It only reads r: one RetryConfig is shared by concurrent runs.
func (r *RetryConfig) delay(attempt int) time.Duration {
	base := r.BaseDelay
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	maxD := r.maxDelay()
	d := base << min(uint(attempt), 30) // 500ms, 1s, 2s, 4s…; shift bounded, overflow caught below
	if d > maxD || d <= 0 {
		d = maxD
	}
	if j := d / 4; j > 0 {
		d -= rand.N(j)
	}
	return d
}

// retryLoop runs call and retries transient errors per al.Retry. call
// reports whether it streamed content to the consumer; once it has, no
// retry follows. The gate applies to the first attempt too: a retry would
// replay the whole answer into the same stream, and truncation errors
// always arrive after content, so without it every capped response would
// duplicate itself and pay for a second full generation. source tags the
// retry thoughts ("" for the main call, "reflect:<n>" for a critique).
func (al *AgentLoop) retryLoop(ctx context.Context, st *iterationState, source string, call func(context.Context) (bool, error)) error {
	emitted, err := call(ctx)
	if err == nil || al.Retry == nil || emitted || !isRetryable(err) {
		return err
	}
	for attempt := 0; attempt < al.Retry.MaxRetries; attempt++ {
		delay := al.Retry.retryDelay(attempt, err)
		ev := Event(ThoughtEvent{
			Message: fmt.Sprintf("LLM error (%v). Retrying in %s (attempt %d/%d)...", err, delay, attempt+1, al.Retry.MaxRetries),
		})
		ev.Source = source
		al.emit(ctx, st.sessionKey, st.streamChan, ev)
		if al.Retry.OnAttempt != nil {
			// 1-indexed: the user-visible "attempt 1/3" matches the loop's
			// retry semantics ("first retry"). Hook runs synchronously so
			// span events / metric increments stay associated with the loop
			// goroutine.
			al.Retry.OnAttempt(ctx, attempt+1, err, delay)
		}
		if werr := sleepCtx(ctx, delay); werr != nil {
			return werr
		}
		emitted, err = call(ctx)
		if err == nil || emitted || !isRetryable(err) {
			break
		}
	}
	return err
}

// sleepCtx waits d or until ctx is done, returning ctx.Err() in the
// latter case. The timer is stopped on cancel so it never outlives the
// wait.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retryAfterer is the consumer-side view of a provider error that carries
// the server's Retry-After hint (a 429 or 503 response). Providers wrap
// their status errors in a type with this method; it is found through any
// wrapping with errors.As.
type retryAfterer interface {
	RetryAfter() time.Duration
}

// retryDelay is the wait before retry attempt (0-based) after err: the
// exponential backoff, or the server's Retry-After when longer, capped at
// MaxDelay. Retrying before the server's hint mostly earns another 429.
func (r *RetryConfig) retryDelay(attempt int, err error) time.Duration {
	d := r.delay(attempt)
	var ra retryAfterer
	if !errors.As(err, &ra) {
		return d
	}
	return min(max(d, ra.RetryAfter()), r.maxDelay())
}

// maxDelay is MaxDelay, or 30s when unset.
func (r *RetryConfig) maxDelay() time.Duration {
	if r.MaxDelay > 0 {
		return r.MaxDelay
	}
	return 30 * time.Second
}

// isRetryable returns false for errors that fail identically on every
// attempt: context-level cancellation, a provider content-policy stop
// (deterministic for a given prompt — retrying only burns the budget), and a
// message the adapter cannot render (the same bytes fail the same way), and
// an auth or configuration rejection (a bad key fails every attempt), and a
// context-window stop (the same request overflows the same window; the fix
// is a smaller request, not another attempt), and a BeforeLLMHook refusal
// (no call was made; a spent budget stays spent).
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	return !errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, ErrLLMContentBlocked) &&
		!errors.Is(err, ErrUnrenderablePart) &&
		!errors.Is(err, ErrLLMAuth) &&
		!errors.Is(err, ErrHookRejected) &&
		!errors.Is(err, ErrLLMContextWindow)
}
