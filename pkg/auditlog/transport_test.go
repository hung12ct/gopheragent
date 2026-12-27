package auditlog

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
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

// quietProxy forwards TCP until hush is called; the connections open at that
// moment then stay open and carry nothing, as when a balancer drops a flow
// without a reset. New connections work.
type quietProxy struct {
	addr  string
	mu    sync.Mutex
	flows []*atomic.Bool
}

func newQuietProxy(t *testing.T, target string) *quietProxy {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	p := &quietProxy{addr: lis.Addr().String()}
	go func() {
		for {
			in, err := lis.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				_ = in.Close()
				continue
			}
			t.Cleanup(func() { _ = in.Close(); _ = out.Close() })
			quiet := new(atomic.Bool)
			p.mu.Lock()
			p.flows = append(p.flows, quiet)
			p.mu.Unlock()
			go pipe(out, in, quiet)
			go pipe(in, out, quiet)
		}
	}()
	return p
}

func pipe(dst io.Writer, src io.Reader, quiet *atomic.Bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		if !quiet.Load() {
			_, _ = dst.Write(buf[:n])
		}
	}
}

func (p *quietProxy) hush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, q := range p.flows {
		q.Store(true)
	}
}

func TestClient_LeavesADeadConnection(t *testing.T) {
	t.Run("grpc", func(t *testing.T) {
		r := &logsReceiver{}
		p := newQuietProxy(t, startGRPCReceiver(t, r))
		c := newTestClient(t, Config{Endpoint: p.addr, Insecure: true, Timeout: 300 * time.Millisecond})
		testDeadConnection(t, c, p, r)
	})
	t.Run("http2", func(t *testing.T) {
		r := &logsReceiver{}
		var got http.Header
		srv := httptest.NewUnstartedServer(httpHandler(r, &got))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.CloseClientConnections)
		p := newQuietProxy(t, srv.Listener.Addr().String())
		ca := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
		tc, err := (&Config{CAFile: ca}).tlsConfig()
		if err != nil {
			t.Fatal(err)
		}
		tc.NextProtos = []string{"h2"}
		c := newTestClient(t, Config{Endpoint: p.addr, Protocol: ProtocolHTTP, TLS: tc, Timeout: 300 * time.Millisecond})
		testDeadConnection(t, c, p, r)
	})
}

func testDeadConnection(t *testing.T, c *Client, p *quietProxy, r *logsReceiver) {
	t.Helper()
	if err := c.Send(context.Background(), sampleEvent); err != nil {
		t.Fatalf("healthy connection: %v", err)
	}
	p.hush()
	if err := c.Send(context.Background(), sampleEvent); err != nil {
		t.Fatalf("after the connection went quiet: %v", err)
	}
	if n := len(r.records()); n != 2 {
		t.Fatalf("collector holds %d records, want 2", n)
	}
}

// Calls still running on a connection that is replaced must finish on it.
func TestGRPC_ReplacedConnectionFinishesItsCalls(t *testing.T) {
	r := &logsReceiver{gate: make(chan struct{})}
	e, err := newGRPCExporter(context.Background(), Config{Endpoint: startGRPCReceiver(t, r)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.close() })
	req := buildRequest(nil, nil)
	slow := make(chan error, 1)
	go func() { _, err := e.export(context.Background(), req); slow <- err }()
	for old := e.cur; old.GetState() != connectivity.Ready; {
		time.Sleep(time.Millisecond)
	}
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	first := e.acquire()
	e.release(first, false)
	if _, err := e.export(short, req); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if next := e.acquire(); next == first {
		t.Fatal("the connection was not replaced")
	} else {
		e.release(next, false)
	}
	close(r.gate)
	if err := <-slow; err != nil {
		t.Fatalf("a call on the replaced connection failed: %v", err)
	}
}
