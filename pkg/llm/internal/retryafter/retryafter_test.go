package retryafter

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFromHeader(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		h    http.Header
		want time.Duration
	}{
		{"none", http.Header{}, 0},
		{"seconds", http.Header{"Retry-After": {"7"}}, 7 * time.Second},
		{"http date", http.Header{"Retry-After": {now.Add(30 * time.Second).Format(http.TimeFormat)}}, 30 * time.Second},
		{"past date", http.Header{"Retry-After": {now.Add(-time.Minute).Format(http.TimeFormat)}}, 0},
		{"ms wins", http.Header{"Retry-After-Ms": {"1500"}, "Retry-After": {"7"}}, 1500 * time.Millisecond},
		{"garbage", http.Header{"Retry-After": {"soon"}}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FromHeader(tt.h, now); got != tt.want {
				t.Fatalf("FromHeader = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWrapKeepsChain(t *testing.T) {
	base := errors.New("429")
	if Wrap(base, 0) != base {
		t.Fatal("zero delay must return err unchanged")
	}
	err := Wrap(base, time.Second)
	var ra interface{ RetryAfter() time.Duration }
	if !errors.As(err, &ra) || ra.RetryAfter() != time.Second || !errors.Is(err, base) {
		t.Fatalf("wrapped error lost its delay or chain: %v", err)
	}
}

func TestDoerFillsSlot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	var slot Slot
	req, _ := http.NewRequestWithContext(WithSlot(context.Background(), &slot), http.MethodGet, srv.URL, nil)
	resp, err := Doer{Base: srv.Client()}.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()
	if slot.After != 3*time.Second {
		t.Fatalf("slot = %v, want 3s", slot.After)
	}
}
