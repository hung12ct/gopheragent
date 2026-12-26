package auditlog

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

var (
	// ErrRejected wraps a collector's refusal of one or more records.
	ErrRejected = errors.New("auditlog: records rejected")
	// ErrClosed is returned by Send after Close.
	ErrClosed = errors.New("auditlog: client closed")
	// ErrBufferFull is returned by Send in ModeBatch when the buffer has no
	// room: those events were dropped and counted.
	ErrBufferFull = errors.New("auditlog: batch buffer full")
)

// Mode selects when Send returns.
type Mode int

const (
	// ModeBlocking (default): Send returns after the collector acknowledged
	// the records. Nothing is buffered; a nil return means written.
	ModeBlocking Mode = iota
	// ModeBatch: Send validates synchronously, then queues; a background
	// worker exports in batches. Higher throughput and no per-event network
	// latency, but a crash loses queued records and a full buffer drops
	// (ErrBufferFull). Call Flush or Close to drain.
	ModeBatch
)

// Emitter is the narrow interface the agent integrations depend on, so tests
// and adopters can substitute their own sink.
type Emitter interface {
	Send(ctx context.Context, events ...Event) error
}

// SyncEmitter is implemented by emitters that can bypass their buffering.
// WithFailClosed uses it: a "started" record must be written, not queued,
// before the tool may run.
type SyncEmitter interface {
	SendSync(ctx context.Context, events ...Event) error
}

// Fingerprinter is implemented by emitters configured with an HMAC key.
type Fingerprinter interface {
	Fingerprint(value string) string
}

// exporter is one transport. A failure worth another attempt is a
// *transientError.
type exporter interface {
	export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error)
	close() error
}

// transientError marks an export failure that may pass on a retry.
type transientError struct {
	err   error
	after time.Duration // the wait the collector asked for; 0: none
}

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

// Client ships audit events to an OTLP collector. It is safe for concurrent
// use. A nil *Client is a valid, disabled client: every method is a no-op, so
// code can audit unconditionally and leave enabling it to configuration (see
// FromEnv).
type Client struct {
	cfg     Config
	res     *resourcepb.Resource
	exp     exporter
	enc     *encoder
	metrics *clientMetrics
	batch   *batcher // nil in ModeBlocking
	now     func() time.Time

	mu     sync.Mutex
	closed bool
	sends  sync.WaitGroup // running Sends; Close waits for them
}

var (
	_ Emitter       = (*Client)(nil)
	_ SyncEmitter   = (*Client)(nil)
	_ Fingerprinter = (*Client)(nil)
)

// New validates cfg and connects. The gRPC connection is lazy: a collector
// that is down surfaces on the first Send, not here.
func New(ctx context.Context, cfg Config) (*Client, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.OnError == nil {
		cfg.OnError = func(_ context.Context, err error) { log.Printf("[gopheragent] %v", err) }
	}
	tc, err := cfg.tlsConfig()
	if err != nil {
		return nil, err
	}
	var exp exporter
	if cfg.Protocol == ProtocolHTTP {
		exp = newHTTPExporter(cfg, tc)
	} else if exp, err = newGRPCExporter(ctx, cfg, tc); err != nil {
		return nil, err
	}
	c := &Client{cfg: cfg, res: buildResource(cfg), exp: exp, enc: newEncoder(cfg.HMACKey), metrics: newClientMetrics(cfg.Meter), now: time.Now}
	if cfg.Mode == ModeBatch {
		c.batch = newBatcher(c, cfg.Batch)
	}
	return c, nil
}

// Send validates every event and delivers them per the client's Mode. If any
// event is invalid, none is sent.
func (c *Client) Send(ctx context.Context, events ...Event) error {
	if c == nil {
		return nil
	}
	if !c.begin() {
		return ErrClosed
	}
	defer c.sends.Done()
	items, err := c.encode(ctx, events)
	if err != nil || len(items) == 0 {
		return err
	}
	if c.batch != nil {
		return c.batch.enqueue(ctx, items)
	}
	return c.sendItems(ctx, items)
}

// SendSync delivers synchronously regardless of Mode, like ModeBlocking.
func (c *Client) SendSync(ctx context.Context, events ...Event) error {
	if c == nil {
		return nil
	}
	if !c.begin() {
		return ErrClosed
	}
	defer c.sends.Done()
	items, err := c.encode(ctx, events)
	if err != nil || len(items) == 0 {
		return err
	}
	return c.sendItems(ctx, items)
}

// begin registers a running Send, to be ended with sends.Done. It reports
// false once the client is closed.
func (c *Client) begin() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.sends.Add(1)
	return true
}

// Fingerprint returns Hash(HMACKey, value), or "" without a key.
func (c *Client) Fingerprint(value string) string {
	if c == nil || c.cfg.HMACKey == nil {
		return ""
	}
	return Hash(c.cfg.HMACKey, value)
}

// Flush blocks until every event queued before the call is exported (or its
// failure reported to OnError). A no-op in ModeBlocking.
func (c *Client) Flush(ctx context.Context) error {
	if c == nil || c.batch == nil {
		return nil
	}
	return c.batch.flush(ctx)
}

// Close waits for running Sends, drains the batch buffer (ModeBatch) and
// releases the connection, which cuts off whatever is still running when ctx
// ends. Send fails with ErrClosed afterwards.
func (c *Client) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	drainErr := waitFor(ctx, &c.sends)
	if c.batch != nil {
		drainErr = errors.Join(drainErr, c.batch.close(ctx))
	}
	if err := c.exp.close(); err != nil {
		return errors.Join(drainErr, fmt.Errorf("auditlog: close: %w", err))
	}
	return drainErr
}

// waitFor waits for wg, at most until ctx ends.
func waitFor(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("auditlog: close: sends still running: %w", ctx.Err())
	}
}

// encode validates and encodes events; if any is invalid, none is returned.
func (c *Client) encode(ctx context.Context, events []Event) ([]item, error) {
	items, err := encodeEvents(ctx, events, c.now())
	if err != nil {
		c.metrics.count(ctx, events, resultInvalid)
	}
	return items, err
}

// sendItems exports items, split into requests a collector accepts. The first
// failure ends it: the events not yet sent are counted as failed.
func (c *Client) sendItems(ctx context.Context, items []item) error {
	sent := 0
	for part := range splitItems(items) {
		if err := c.sendRequest(ctx, part); err != nil {
			c.metrics.countItems(ctx, items[sent+len(part):], resultFailed)
			if sent > 0 {
				err = fmt.Errorf("auditlog: %d of %d events were sent: %w", sent, len(items), err)
			}
			return err
		}
		sent += len(part)
	}
	return nil
}

// sendRequest exports one request, recording the outcome.
func (c *Client) sendRequest(ctx context.Context, items []item) error {
	recs := make([]*logspb.LogRecord, len(items))
	for i, it := range items {
		recs[i] = c.enc.record(it)
	}
	start := time.Now()
	err := c.exportWithRetry(ctx, buildRequest(c.res, recs))
	c.metrics.observe(ctx, time.Since(start), err)
	result := resultSent
	if err != nil {
		result = resultFailed
	}
	c.metrics.countItems(ctx, items, result)
	return err
}

// exportWithRetry retries transient failures up to MaxAttempts, always bounded
// by ctx. It waits 100ms, 200ms, ... or as long as the collector asked, but
// never more than Timeout: a tool call may be waiting on the record.
func (c *Client) exportWithRetry(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	backoff := 100 * time.Millisecond
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
		resp, err := c.exp.export(attemptCtx, req)
		cancel()
		if err == nil {
			return checkPartial(resp)
		}
		var transient *transientError
		if !errors.As(err, &transient) || attempt >= c.cfg.MaxAttempts {
			return fmt.Errorf("auditlog: export: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("auditlog: export: %w (last error: %v)", ctx.Err(), err)
		case <-time.After(min(max(backoff, transient.after), c.cfg.Timeout)):
		}
		backoff *= 2
	}
}

// Self-metric results.
const (
	resultSent    = "sent"
	resultFailed  = "failed"
	resultInvalid = "invalid"
	resultDropped = "dropped"
)

var allKinds = []string{
	ToolInvocation{}.Kind(), ApprovalDecision{}.Kind(), PolicyDecision{}.Kind(), SecurityViolation{}.Kind(),
	DataAccess{}.Kind(), DataModification{}.Kind(), ConfigurationChange{}.Kind(), Custom{}.Kind(),
}

// clientMetrics holds the self-health instruments. Attribute sets for every
// (kind, result) pair are built once, so counting allocates nothing.
type clientMetrics struct {
	records  metric.Int64Counter
	duration metric.Float64Histogram
	sets     map[[2]string]metric.MeasurementOption
	okSet    metric.MeasurementOption
	errSet   metric.MeasurementOption
}

func newClientMetrics(m metric.Meter) *clientMetrics {
	if m == nil {
		return nil
	}
	cm := &clientMetrics{sets: make(map[[2]string]metric.MeasurementOption, len(allKinds)*4)}
	cm.records, _ = m.Int64Counter("gopheragent.audit.records",
		metric.WithUnit("{record}"), metric.WithDescription("Audit records by kind and result."))
	cm.duration, _ = m.Float64Histogram("gopheragent.audit.export.duration",
		metric.WithUnit("s"), metric.WithDescription("Audit export request latency."))
	for _, k := range allKinds {
		for _, r := range []string{resultSent, resultFailed, resultInvalid, resultDropped} {
			cm.sets[[2]string{k, r}] = metric.WithAttributeSet(attribute.NewSet(
				attribute.String("kind", k), attribute.String("result", r)))
		}
	}
	cm.okSet = metric.WithAttributeSet(attribute.NewSet(attribute.Bool("error", false)))
	cm.errSet = metric.WithAttributeSet(attribute.NewSet(attribute.Bool("error", true)))
	return cm
}

func (cm *clientMetrics) count(ctx context.Context, events []Event, result string) {
	if cm == nil || cm.records == nil {
		return
	}
	for _, e := range events {
		if e != nil {
			cm.records.Add(ctx, 1, cm.sets[[2]string{e.Kind(), result}])
		}
	}
}

func (cm *clientMetrics) countItems(ctx context.Context, items []item, result string) {
	if cm == nil || cm.records == nil {
		return
	}
	for _, it := range items {
		cm.records.Add(ctx, 1, cm.sets[[2]string{it.kind, result}])
	}
}

func (cm *clientMetrics) observe(ctx context.Context, d time.Duration, err error) {
	if cm == nil || cm.duration == nil {
		return
	}
	set := cm.okSet
	if err != nil {
		set = cm.errSet
	}
	cm.duration.Record(ctx, d.Seconds(), set)
}
