package auditlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"
)

// Multi fans events out to several emitters in parallel — keep two
// independent destinations (say the collector and a local JSONLWriter) so one
// outage doesn't lose the trail. Send returns at the first destination that
// has the events, so one that is slow or down does not hold up the agent, and
// fails only when every destination fails. The other deliveries go on in the
// background, and their failures go to OnError.
//
// A destination that lags may hold events out of order: go by their time,
// which is the same in every copy. Close the Multi before its destinations, so
// background deliveries can finish.
func Multi(emitters ...Emitter) *MultiEmitter {
	return &MultiEmitter{dests: destinations(emitters)}
}

// MultiAll is Multi that waits for every emitter and requires each to succeed.
func MultiAll(emitters ...Emitter) *MultiEmitter {
	return &MultiEmitter{dests: destinations(emitters), all: true}
}

// maxLagging bounds the background deliveries of one destination. Past it the
// destination is skipped, and the skip reported, until it catches up.
const maxLagging = 256

// MultiEmitter is the Emitter made by Multi and MultiAll.
type MultiEmitter struct {
	// OnError receives the failure of one destination when Send succeeded
	// without it: a second copy that is not being kept. Default: log. Set it
	// before the first Send; it must be safe for concurrent use.
	OnError func(ctx context.Context, err error)

	dests []*destination
	all   bool

	mu         sync.Mutex
	closed     bool
	deliveries sync.WaitGroup
}

type destination struct {
	Emitter
	number  int // position in the arguments, from 1
	lagging int // background deliveries; guarded by MultiEmitter.mu
}

// destinations leaves out disabled (nil) clients: they accept everything and
// keep nothing, so their success must not count as a copy.
func destinations(emitters []Emitter) []*destination {
	out := make([]*destination, 0, len(emitters))
	for i, e := range emitters {
		if c, ok := e.(*Client); ok && c == nil {
			continue
		}
		out = append(out, &destination{Emitter: e, number: i + 1})
	}
	return out
}

var (
	_ Emitter       = (*MultiEmitter)(nil)
	_ SyncEmitter   = (*MultiEmitter)(nil)
	_ Fingerprinter = (*MultiEmitter)(nil)
)

// Send implements Emitter.
func (m *MultiEmitter) Send(ctx context.Context, events ...Event) error {
	return m.fanOut(ctx, events, Emitter.Send)
}

// SendSync bypasses buffering on every emitter that supports it.
func (m *MultiEmitter) SendSync(ctx context.Context, events ...Event) error {
	return m.fanOut(ctx, events, func(e Emitter, ctx context.Context, events ...Event) error {
		if s, ok := e.(SyncEmitter); ok {
			return s.SendSync(ctx, events...)
		}
		return e.Send(ctx, events...)
	})
}

// Fingerprint delegates to the first emitter holding a key.
func (m *MultiEmitter) Fingerprint(value string) string {
	for _, d := range m.dests {
		if f, ok := d.Emitter.(Fingerprinter); ok {
			if fp := f.Fingerprint(value); fp != "" {
				return fp
			}
		}
	}
	return ""
}

// Close waits for the deliveries still running, at most until ctx ends. It
// does not close the destinations. Send fails with ErrClosed afterwards.
func (m *MultiEmitter) Close(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return waitFor(ctx, &m.deliveries)
}

type sendFunc func(e Emitter, ctx context.Context, events ...Event) error

func (m *MultiEmitter) fanOut(ctx context.Context, events []Event, send sendFunc) error {
	if len(m.dests) == 0 {
		return nil // every destination is a disabled client
	}
	// A background delivery may encode after this Send returned: give it
	// events nobody changes, all with the same time.
	events, err := snapshotEvents(events, time.Now())
	if err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	m.deliveries.Add(len(m.dests))
	// Decided before this Send's own deliveries can count as lagging.
	full := make([]bool, len(m.dests))
	for i, d := range m.dests {
		full[i] = d.lagging >= maxLagging
	}
	m.mu.Unlock()

	// ctx ends the deliveries only while the caller is waiting on them.
	sendCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	f := &fanOut{m: m, ctx: sendCtx, open: make(map[*destination]struct{}, len(m.dests)), answered: make(chan struct{})}
	for _, d := range m.dests {
		f.open[d] = struct{}{}
	}
	for i, d := range m.dests {
		if full[i] {
			f.finish(d, fmt.Errorf("%w: %d deliveries still running", ErrBufferFull, maxLagging))
			m.deliveries.Done()
			continue
		}
		go func() {
			defer m.deliveries.Done()
			f.finish(d, send(d.Emitter, sendCtx, events...))
		}()
	}
	<-f.answered
	stop()
	return f.err
}

func (m *MultiEmitter) report(ctx context.Context, err error) {
	if m.OnError != nil {
		m.OnError(ctx, err)
		return
	}
	log.Printf("[gopheragent] %v", err)
}

// fanOut is one Send in progress. MultiEmitter.mu guards its fields; err is
// final once answered closes.
type fanOut struct {
	m        *MultiEmitter
	ctx      context.Context
	open     map[*destination]struct{} // deliveries still running
	failures []error
	ok       bool // Send has its answer: a success
	err      error
	answered chan struct{}
}

// finish records one delivery's outcome and, when that settles the Send,
// answers it. Failures the caller will not be told of are reported.
func (f *fanOut) finish(d *destination, err error) {
	if err != nil {
		err = fmt.Errorf("auditlog: destination %d: %w", d.number, err)
	}
	for _, unseen := range f.settle(d, err) {
		f.m.report(f.ctx, unseen)
	}
}

// settle updates the state for finish and returns the failures to report.
func (f *fanOut) settle(d *destination, err error) []error {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	delete(f.open, d)
	if f.ok { // already answered: this one was in the background
		d.lagging--
		if err != nil {
			return []error{err}
		}
		return nil
	}
	if err != nil {
		f.failures = append(f.failures, err)
	}
	switch {
	case err == nil && !f.m.all:
		f.ok = true
		for rest := range f.open {
			rest.lagging++
		}
		close(f.answered)
		return f.failures
	case len(f.open) == 0:
		if len(f.failures) > 0 {
			f.err = fmt.Errorf("auditlog: %d of %d destinations failed: %w", len(f.failures), len(f.m.dests), errors.Join(f.failures...))
		}
		close(f.answered)
	}
	return nil
}

// snapshotEvents copies events; nil ones are left for the emitters to refuse.
func snapshotEvents(events []Event, at time.Time) ([]Event, error) {
	out := make([]Event, len(events))
	for i, e := range events {
		if e == nil {
			continue
		}
		s, err := e.snapshot(at)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// JSONLWriter writes each event as one JSON line to w — a local audit device
// for development or as Multi's second destination. Writes are serialized;
// rotation and fsync policy belong to w.
type JSONLWriter struct {
	mu  sync.Mutex
	w   io.Writer
	now func() time.Time
}

// NewJSONLWriter returns a JSONLWriter on w.
func NewJSONLWriter(w io.Writer) *JSONLWriter { return &JSONLWriter{w: w, now: time.Now} }

// Send validates every event, then writes one line per event: the same body
// the OTLP client sends, wrapped with its event name.
func (j *JSONLWriter) Send(ctx context.Context, events ...Event) error {
	items, err := encodeEvents(ctx, events, j.now())
	if err != nil {
		return err
	}
	var buf []byte
	for _, it := range items {
		buf = append(buf, `{"event_name":"`+it.name+`","event":`...)
		buf = append(append(buf, it.body...), "}\n"...)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, err := j.w.Write(buf); err != nil {
		return fmt.Errorf("auditlog: jsonl write: %w", err)
	}
	return nil
}
