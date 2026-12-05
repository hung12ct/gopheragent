package agent

import (
	"context"
	"errors"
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
	maxD := r.MaxDelay
	if maxD <= 0 {
		maxD = 30 * time.Second
	}
	d := base << min(uint(attempt), 30) // 500ms, 1s, 2s, 4s…; shift bounded, overflow caught below
	if d > maxD || d <= 0 {
		d = maxD
	}
	if j := d / 4; j > 0 {
		d -= rand.N(j)
	}
	return d
}

// isRetryable returns false for errors that fail identically on every
// attempt: context-level cancellation, a provider content-policy stop
// (deterministic for a given prompt — retrying only burns the budget), and a
// message the adapter cannot render (the same bytes fail the same way), and
// an auth or configuration rejection (a bad key fails every attempt).
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	return !errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, ErrLLMContentBlocked) &&
		!errors.Is(err, ErrUnrenderablePart) &&
		!errors.Is(err, ErrLLMAuth)
}
