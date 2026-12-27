package auditlog

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// grpcExporter exports over one connection at a time. A call that times out
// ends its stream only, so when a balancer drops the flow without a reset,
// every retry would use the same dead connection until the OS gives up on it,
// minutes later. Such a connection is replaced instead. (Keepalive pings
// would not do: servers refuse them more often than every 5 minutes.)
type grpcExporter struct {
	target string
	creds  credentials.TransportCredentials
	md     metadata.MD
	opts   []grpc.CallOption

	mu     sync.Mutex
	cur    *grpcConn
	closed bool
}

// grpcConn counts the calls on a connection, so a retired one closes after
// the last of them. mu of its grpcExporter guards the fields.
type grpcConn struct {
	*grpc.ClientConn
	calls   int
	retired bool
}

func newGRPCExporter(_ context.Context, cfg Config, tc *tls.Config) (*grpcExporter, error) {
	creds := insecure.NewCredentials()
	if tc != nil {
		creds = credentials.NewTLS(tc)
	}
	e := &grpcExporter{target: cfg.Endpoint, creds: creds, md: metadata.New(cfg.Headers)}
	if cfg.Gzip {
		e.opts = append(e.opts, grpc.UseCompressor(grpcgzip.Name))
	}
	conn, err := e.dial()
	if err != nil {
		return nil, err
	}
	e.cur = conn
	return e, nil
}

// dial prepares a connection; the network is first used by a call.
func (e *grpcExporter) dial() (*grpcConn, error) {
	conn, err := grpc.NewClient(e.target, grpc.WithTransportCredentials(e.creds))
	if err != nil {
		return nil, fmt.Errorf("auditlog: grpc dial %s: %w", e.target, err)
	}
	return &grpcConn{ClientConn: conn}, nil
}

func (e *grpcExporter) export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	if len(e.md) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, e.md)
	}
	conn := e.acquire()
	resp, err := collogspb.NewLogsServiceClient(conn).Export(ctx, req, e.opts...)
	// Only a connection that was up is suspect: one still connecting is
	// already looking for a way through, and replacing it would start over.
	e.release(conn, status.Code(err) == codes.DeadlineExceeded && conn.GetState() == connectivity.Ready)
	if err != nil {
		switch status.Code(err) {
		case codes.Unavailable, codes.ResourceExhausted, codes.Aborted, codes.DeadlineExceeded:
			return nil, &transientError{err: err, after: retryDelay(err)}
		}
		return nil, err
	}
	return resp, nil
}

func (e *grpcExporter) acquire() *grpcConn {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cur.calls++
	return e.cur
}

// release ends one call on conn; with suspect, later calls get a new
// connection.
func (e *grpcExporter) release(conn *grpcConn, suspect bool) {
	e.mu.Lock()
	conn.calls--
	if suspect && conn == e.cur && !e.closed {
		if next, err := e.dial(); err == nil { // the same target parsed before
			conn.retired, e.cur = true, next
		}
	}
	unused := conn.retired && conn.calls == 0
	e.mu.Unlock()
	if unused {
		_ = conn.Close()
	}
}

func (e *grpcExporter) close() error {
	e.mu.Lock()
	e.closed = true
	conn := e.cur
	e.mu.Unlock()
	return conn.Close()
}

// retryDelay is the wait a gRPC collector asked for, or 0.
func retryDelay(err error) time.Duration {
	for _, d := range status.Convert(err).Details() {
		if ri, ok := d.(*errdetails.RetryInfo); ok {
			return ri.GetRetryDelay().AsDuration()
		}
	}
	return 0
}

type httpExporter struct {
	url     string
	client  *http.Client
	headers map[string]string
	gzip    bool
}

func newHTTPExporter(cfg Config, tc *tls.Config) *httpExporter {
	scheme := "https"
	if tc == nil {
		scheme = "http"
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tc
	// An HTTP/2 connection also outlives a timed-out request. A ping finds a
	// dead one within the time one attempt has.
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: cfg.Timeout / 2, PingTimeout: cfg.Timeout / 2}
	return &httpExporter{
		url: scheme + "://" + cfg.Endpoint + "/v1/logs",
		// A followed redirect turns the POST into a GET, and the empty 200
		// that answers it would read as records delivered.
		client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		headers: cfg.Headers,
		gzip:    cfg.Gzip,
	}
}

func (e *httpExporter) export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	body, err := proto.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("auditlog: marshal request: %w", err)
	}
	if e.gzip {
		if body, err = gzipBytes(body); err != nil {
			return nil, err
		}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("auditlog: build request: %w", err)
	}
	hreq.Header.Set("Content-Type", "application/x-protobuf")
	if e.gzip {
		hreq.Header.Set("Content-Encoding", "gzip")
	}
	for k, v := range e.headers {
		hreq.Header.Set(k, v)
	}
	hresp, err := e.client.Do(hreq)
	if err != nil {
		return nil, &transientError{err: err} // network error
	}
	defer hresp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(hresp.Body, 1<<20))
	if err != nil {
		return nil, &transientError{err: fmt.Errorf("auditlog: read response: %w", err)}
	}
	if hresp.StatusCode/100 != 2 {
		err := fmt.Errorf("auditlog: collector returned %s: %s", hresp.Status, strings.TrimSpace(string(raw[:min(len(raw), 256)])))
		switch hresp.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, &transientError{err: err, after: parseRetryAfter(hresp.Header.Get("Retry-After"), time.Now())}
		}
		return nil, err
	}
	var resp collogspb.ExportLogsServiceResponse
	if err := proto.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("auditlog: decode response: %w", err)
	}
	return &resp, nil
}

// parseRetryAfter reads a Retry-After header: seconds or an HTTP date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	if secs, err := strconv.ParseUint(v, 10, 31); err == nil {
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

func (e *httpExporter) close() error {
	e.client.CloseIdleConnections()
	return nil
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, fmt.Errorf("auditlog: gzip: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("auditlog: gzip: %w", err)
	}
	return buf.Bytes(), nil
}
