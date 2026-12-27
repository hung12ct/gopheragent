package auditlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
)

func TestMulti(t *testing.T) {
	ok, down := &fakeEmitter{}, &fakeEmitter{err: errors.New("down")}
	if err := Multi(down, ok).Send(actorCtx(), sampleEvent); err != nil || len(ok.events) != 1 {
		t.Fatalf("Multi with one healthy destination: err=%v delivered=%d", err, len(ok.events))
	}
	if err := Multi(down, &fakeEmitter{err: errors.New("also down")}).Send(actorCtx(), sampleEvent); err == nil || !strings.Contains(err.Error(), "2 of 2") {
		t.Fatalf("all destinations down must fail: %v", err)
	}
	var disabled *Client
	if err := Multi(disabled, down).Send(actorCtx(), sampleEvent); err == nil {
		t.Fatal("a disabled client counted as a copy")
	}
	if err := Multi(disabled).Send(actorCtx(), sampleEvent); err != nil {
		t.Fatalf("auditing off must stay a no-op: %v", err)
	}
	if err := MultiAll(down, ok).Send(actorCtx(), sampleEvent); err == nil {
		t.Fatal("MultiAll must fail when any destination fails")
	}
	keyed := &fakeEmitter{key: testKey}
	m := MultiAll(&fakeEmitter{}, keyed)
	if fp := m.Fingerprint("x"); fp != Hash(testKey, "x") {
		t.Fatalf("Multi fingerprint = %q", fp)
	}
	if err := m.SendSync(actorCtx(), sampleEvent); err != nil || keyed.syncs != 1 {
		t.Fatalf("Multi.SendSync must use each destination's SendSync: err=%v syncs=%d", err, keyed.syncs)
	}
}

func TestJSONLWriter(t *testing.T) {
	var buf bytes.Buffer
	w := NewJSONLWriter(&buf)
	if err := w.Send(context.Background(), sampleEvent, ApprovalDecision{Common: Common{TenantID: "a"}, Tool: "t", Decision: DecisionApproved}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %q", buf.String())
	}
	var line struct {
		EventName string         `json:"event_name"`
		Event     map[string]any `json:"event"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil || line.EventName != "gopheragent.audit.DataModification.v1" || line.Event["tenant_id"] != "acme" {
		t.Fatalf("line = %s (%v)", lines[0], err)
	}
	if err := w.Send(context.Background(), ToolInvocation{}); !errors.Is(err, ErrInvalidEvent) {
		t.Fatal("JSONLWriter must validate")
	}
}

func TestSelfMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t")

	good := newTestClient(t, Config{Endpoint: startGRPCReceiver(t, &logsReceiver{}), Insecure: true, Meter: meter})
	_ = good.Send(context.Background(), sampleEvent, sampleEvent)
	_ = good.Send(context.Background(), ToolInvocation{Tool: "x", Outcome: OutcomeSuccess})
	bad := newTestClient(t, Config{Endpoint: startGRPCReceiver(t, &logsReceiver{failFirst: 9, failCode: codes.PermissionDenied}), Insecure: true, Meter: meter})
	_ = bad.Send(context.Background(), sampleEvent)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	var sawDuration bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					k, _ := dp.Attributes.Value(attribute.Key("kind"))
					r, _ := dp.Attributes.Value(attribute.Key("result"))
					got[k.AsString()+"/"+r.AsString()] += dp.Value
				}
			case metricdata.Histogram[float64]:
				sawDuration = m.Name == "gopheragent.audit.export.duration"
			}
		}
	}
	want := map[string]int64{"DataModification/sent": 2, "ToolInvocation/invalid": 1, "DataModification/failed": 1}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("records %s = %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	if !sawDuration {
		t.Fatal("export duration histogram not recorded")
	}
}

// stuckEmitter answers when released, or when its ctx ends.
type stuckEmitter struct {
	fakeEmitter
	release chan struct{}
}

func (s *stuckEmitter) Send(ctx context.Context, evs ...Event) error {
	select {
	case <-s.release:
		return s.fakeEmitter.Send(ctx, evs...)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *stuckEmitter) SendSync(ctx context.Context, evs ...Event) error { return s.Send(ctx, evs...) }

// errorLog collects what OnError is given.
type errorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *errorLog) add(_ context.Context, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, err)
}

func (l *errorLog) all() []error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.errs)
}

func TestMulti_ReportsTheDestinationThatFailed(t *testing.T) {
	down := errors.New("collector down")
	var got errorLog
	m := Multi(&fakeEmitter{err: down}, &fakeEmitter{})
	m.OnError = got.add
	for range 20 { // the failure may come before or after the success
		if err := m.Send(actorCtx(), sampleEvent); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	errs := got.all()
	if len(errs) != 20 || !errors.Is(errs[0], down) || !strings.Contains(errs[0].Error(), "destination 1:") {
		t.Fatalf("reported %d failures (%v), want 20 naming destination 1", len(errs), errs)
	}
}

func TestMulti_DoesNotWaitForTheSlowest(t *testing.T) {
	slow, local := &stuckEmitter{release: make(chan struct{})}, &fakeEmitter{}
	m := Multi(slow, local)
	ctx, cancel := context.WithCancel(actorCtx())
	payload := map[string]any{"v": "sent"}
	ev := Custom{Common: Common{TenantID: "acme"}, Name: "x", Payload: payload}
	if err := m.SendSync(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if len(local.events) != 1 {
		t.Fatal("answered without any destination having the event")
	}
	// Neither the end of the request nor a reused payload reaches the copy
	// still on its way.
	cancel()
	payload["v"] = "changed"

	expired, cancelClose := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelClose()
	if err := m.Close(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close with a delivery running = %v, want its ctx's error", err)
	}
	close(slow.release)
	if err := m.Close(context.Background()); err != nil || len(slow.events) != 1 {
		t.Fatalf("Close = %v, slow destination has %d events, want 1", err, len(slow.events))
	}
	a, _ := json.Marshal(slow.events[0])
	b, _ := json.Marshal(local.events[0])
	if !bytes.Equal(a, b) || !strings.Contains(string(a), `"v":"sent"`) || !slow.events[0].common().Time.Equal(local.events[0].common().Time) {
		t.Fatalf("copies differ: %s / %s", a, b)
	}
	if err := m.Send(context.Background(), sampleEvent); !errors.Is(err, ErrClosed) {
		t.Fatalf("Send after Close = %v, want ErrClosed", err)
	}
}

func TestMulti_CancelledWhileNobodyHasIt(t *testing.T) {
	m := Multi(&stuckEmitter{}, &stuckEmitter{})
	ctx, cancel := context.WithTimeout(actorCtx(), 10*time.Millisecond)
	defer cancel()
	if err := m.Send(ctx, sampleEvent); err == nil {
		t.Fatal("Send succeeded with no destination reached")
	}
}

func TestMulti_SkipsADestinationThatNeverCatchesUp(t *testing.T) {
	var got errorLog
	stuck := &stuckEmitter{release: make(chan struct{})}
	m := Multi(stuck, &fakeEmitter{})
	m.OnError = got.add
	const extra = 5
	for range maxLagging + extra {
		if err := m.Send(actorCtx(), sampleEvent); err != nil {
			t.Fatal(err)
		}
	}
	close(stuck.release)
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	errs := got.all()
	if len(errs) != extra || !errors.Is(errs[0], ErrBufferFull) || len(stuck.events) != maxLagging {
		t.Fatalf("skipped %d (%v), delivered %d; want %d and %d", len(errs), errs, len(stuck.events), extra, maxLagging)
	}
	if n := m.dests[0].lagging; n != 0 {
		t.Fatalf("lagging = %d after everything finished", n)
	}
}

func TestMultiAll_WaitsForEveryDestination(t *testing.T) {
	slow := &stuckEmitter{release: make(chan struct{})}
	time.AfterFunc(20*time.Millisecond, func() { close(slow.release) })
	if err := MultiAll(&fakeEmitter{}, slow).Send(actorCtx(), sampleEvent); err != nil || len(slow.events) != 1 {
		t.Fatalf("err = %v, slow destination has %d events", err, len(slow.events))
	}
}
