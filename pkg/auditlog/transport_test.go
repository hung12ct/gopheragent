package auditlog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

func httpClient(t *testing.T, h http.Handler, cfg Config) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg.Endpoint, cfg.Protocol, cfg.Insecure = strings.TrimPrefix(srv.URL, "http://"), ProtocolHTTP, true
	return newTestClient(t, cfg)
}

func TestHTTP_HonorsRetryAfter(t *testing.T) {
	r := &logsReceiver{}
	var got http.Header
	var first time.Time
	var waited time.Duration
	var calls atomic.Int32
	c := httpClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		waited = time.Since(first)
		httpHandler(r, &got)(w, req)
	}), Config{})
	if err := c.Send(context.Background(), sampleEvent); err != nil {
		t.Fatal(err)
	}
	if waited < time.Second {
		t.Fatalf("retried after %s, the collector asked for 1s", waited)
	}
}

// A redirected POST becomes a GET, whose empty 200 reads as an OTLP success.
func TestHTTP_RedirectIsNotDelivery(t *testing.T) {
	c := httpClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/logs" {
			http.Redirect(w, req, "/login", http.StatusFound)
		}
	}), Config{})
	if err := c.Send(context.Background(), sampleEvent); err == nil {
		t.Fatal("Send succeeded, but no collector received the record")
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":                              0,
		"5":                             5 * time.Second,
		"-5":                            0,
		"soon":                          0,
		"Fri, 02 Jan 2026 03:04:35 GMT": 30 * time.Second,
		"Fri, 02 Jan 2026 03:00:00 GMT": 0,
	} {
		if got := parseRetryAfter(v, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %s, want %s", v, got, want)
		}
	}
}

func TestGRPC_ReadsRetryInfo(t *testing.T) {
	st, err := status.New(codes.ResourceExhausted, "slow down").WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(3 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if got := retryDelay(st.Err()); got != 3*time.Second {
		t.Fatalf("delay = %s, want 3s", got)
	}
}

// A collector may ask for an hour; a tool call may be waiting.
func TestRetryWait_IsCappedAtTimeout(t *testing.T) {
	c := httpClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
	}), Config{Timeout: 50 * time.Millisecond, MaxAttempts: 2})
	start := time.Now()
	if err := c.Send(context.Background(), sampleEvent); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s, want a failure in about 50ms", err, time.Since(start))
	}
}
