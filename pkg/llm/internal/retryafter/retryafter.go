// Package retryafter carries a provider's requested retry delay on the
// errors the vendor adapters return. Consumers read it through the
// interface{ RetryAfter() time.Duration } method set, so they need not
// import this package or any vendor SDK.
package retryafter

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

// Error wraps a provider error with the delay the server asked for.
type Error struct {
	Err   error
	After time.Duration
}

func (e *Error) Error() string { return e.Err.Error() }

func (e *Error) Unwrap() error { return e.Err }

// RetryAfter returns the delay the server asked for before a retry.
func (e *Error) RetryAfter() time.Duration { return e.After }

// Wrap returns err carrying after, or err unchanged when after is not
// positive or err is nil.
func Wrap(err error, after time.Duration) error {
	if err == nil || after <= 0 {
		return err
	}
	return &Error{Err: err, After: after}
}

// FromHeader returns the delay in h: retry-after-ms (milliseconds, sent by
// OpenAI and Azure) wins over Retry-After (seconds or an HTTP date). Zero
// when neither is present or parseable.
func FromHeader(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	if v := h.Get("Retry-After-Ms"); v != "" {
		if ms, err := strconv.ParseFloat(v, 64); err == nil && ms > 0 {
			return time.Duration(ms * float64(time.Millisecond))
		}
	}
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		return max(time.Duration(secs*float64(time.Second)), 0)
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// Slot receives the delay of one call's failed HTTP response, for SDKs that
// drop response headers from their errors. Install it on the call's context
// with WithSlot, send the request through a Doer, then read After.
type Slot struct {
	After time.Duration
}

type slotKey struct{}

// WithSlot returns ctx carrying s.
func WithSlot(ctx context.Context, s *Slot) context.Context {
	return context.WithValue(ctx, slotKey{}, s)
}

// HTTPDoer is the request-sending method set http.Client implements.
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// Doer records the delay of an error response into the Slot on the
// request's context. Requests without a Slot pass through untouched.
type Doer struct {
	Base HTTPDoer
}

// Do sends req and records the response's retry delay when it failed.
func (d Doer) Do(req *http.Request) (*http.Response, error) {
	resp, err := d.Base.Do(req)
	if err != nil || resp.StatusCode < http.StatusBadRequest {
		return resp, err
	}
	if s, ok := req.Context().Value(slotKey{}).(*Slot); ok {
		s.After = FromHeader(resp.Header, time.Now())
	}
	return resp, err
}
