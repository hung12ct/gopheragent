package auditlog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// scopeName is the instrumentation scope on every audit record.
const scopeName = "github.com/hung12ct/gopheragent/pkg/auditlog"

// Log-record attribute keys.
const (
	attrEventName = "event.name"
	attrEventID   = "cloudevents.event_id"
	attrEventType = "cloudevents.event_type"
	attrTenantID  = "gopheragent.audit.tenant_id"
)

func strKV(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func intKV(k string, v uint64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(v)}}}
}

// buildResource maps the service identity onto the OTLP Resource.
func buildResource(cfg Config) *resourcepb.Resource {
	res := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strKV("service.name", cfg.ServiceName)}}
	for k, v := range map[string]string{
		"service.namespace":           cfg.ServiceNamespace,
		"service.instance.id":         cfg.ServiceInstanceID,
		"deployment.environment.name": cfg.Environment,
	} {
		if v != "" {
			res.Attributes = append(res.Attributes, strKV(k, v))
		}
	}
	return res
}

// item is one event as it will be sent. It is encoded when Send is called, so
// an event that cannot be encoded fails there, and later changes to its
// payload have no effect. The span context keeps trace correlation in batch
// mode.
type item struct {
	kind, name, tenant string
	body               string
	at, observed       time.Time
	sc                 trace.SpanContext
}

// maxRequestBytes is where a request is cut, well under the 4 MiB that gRPC
// receivers take by default. One larger event still goes out on its own.
const maxRequestBytes = 1 << 20

// size estimates the item's share of a request: its text plus the IDs,
// signature and keys around it.
func (it *item) size() int { return len(it.body) + len(it.tenant) + 768 }

// splitItems cuts items into requests of at most maxRequestBytes.
func splitItems(items []item) iter.Seq[[]item] {
	return func(yield func([]item) bool) {
		start, size := 0, 0
		for i := range items {
			n := items[i].size()
			if i > start && size+n > maxRequestBytes {
				if !yield(items[start:i]) {
					return
				}
				start, size = i, 0
			}
			size += n
		}
		if start < len(items) {
			yield(items[start:])
		}
	}
}

// encodeEvents validates and encodes events, reporting every bad one.
func encodeEvents(ctx context.Context, events []Event, now time.Time) ([]item, error) {
	sc := trace.SpanContextFromContext(ctx)
	items := make([]item, 0, len(events))
	var errs []error
	for _, e := range events {
		it, err := encodeEvent(e, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		it.sc = sc
		items = append(items, it)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return items, nil
}

func encodeEvent(e Event, now time.Time) (item, error) {
	if e == nil {
		return item{}, fmt.Errorf("%w: nil event", ErrInvalidEvent)
	}
	if err := e.Validate(); err != nil {
		return item{}, err
	}
	at := e.common().Time
	if at.IsZero() {
		at = now
	}
	body, err := eventJSON(e, at)
	if err != nil {
		return item{}, fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	if len(body) > maxBodyLen {
		return item{}, fmt.Errorf("%w: %s is %d bytes encoded, max %d", ErrInvalidEvent, e.Kind(), len(body), maxBodyLen)
	}
	return item{
		kind: e.Kind(), name: EventName(e),
		// Protobuf refuses invalid UTF-8, and with it the whole request. The
		// JSON body is already clean.
		tenant: strings.ToValidUTF8(e.common().TenantID, "\uFFFD"),
		body:   string(body), at: at, observed: now,
	}, nil
}

// encoder numbers and signs records. Each client is one stream: a random
// stream ID plus a monotonic sequence, so Verify can find deleted records.
type encoder struct {
	stream string
	seq    atomic.Uint64
	key    []byte // nil: records are numbered but unsigned
}

func newEncoder(key []byte) *encoder {
	return &encoder{stream: newEventID(), key: key}
}

// record turns an encoded event into an OTLP LogRecord: the JSON event as the
// body, identity and integrity fields as attributes, and the event's span as
// trace correlation. The event ID and sequence are fixed here, before any
// retry, so a retried delivery is recognizably the same record. It cannot
// fail: a sequence number given out is a record sent.
func (enc *encoder) record(it item) *logspb.LogRecord {
	r := Record{Stream: enc.stream, Sequence: enc.seq.Add(1), EventID: newEventID(), EventName: it.name, Body: it.body}
	attrs := make([]*commonpb.KeyValue, 0, 7)
	attrs = append(attrs,
		strKV(attrEventName, r.EventName),
		strKV(attrEventID, r.EventID),
		strKV(attrEventType, r.EventName),
		strKV(attrTenantID, it.tenant),
		strKV(attrStream, r.Stream),
		intKV(attrSequence, r.Sequence),
	)
	if enc.key != nil {
		attrs = append(attrs, strKV(attrSignature, sign(enc.key, r)))
	}
	rec := &logspb.LogRecord{
		TimeUnixNano:         uint64(it.at.UnixNano()),
		ObservedTimeUnixNano: uint64(it.observed.UnixNano()),
		SeverityNumber:       logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
		SeverityText:         "INFO",
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: r.Body}},
		Attributes:           attrs,
	}
	if it.sc.IsValid() {
		tid, sid := it.sc.TraceID(), it.sc.SpanID()
		rec.TraceId, rec.SpanId = tid[:], sid[:]
		rec.Flags = uint32(it.sc.TraceFlags())
	}
	return rec
}

// eventJSON marshals e once and prefixes the envelope fields onto the raw
// object — no intermediate map, and a stable field order.
func eventJSON(e Event, at time.Time) ([]byte, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("auditlog: encoding %s: %w", e.Kind(), err)
	}
	buf := make([]byte, 0, len(raw)+96)
	buf = append(buf, `{"kind":"`...)
	buf = append(buf, e.Kind()...)
	buf = append(buf, `","schema_version":"`+SchemaVersion+`","time":"`...)
	buf = at.UTC().AppendFormat(buf, time.RFC3339Nano)
	buf = append(buf, '"')
	if len(raw) > 2 { // raw is a JSON object: splice its fields after ours
		buf = append(buf, ',')
		buf = append(buf, raw[1:]...)
	} else {
		buf = append(buf, '}')
	}
	return buf, nil
}

func newEventID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails: crypto/rand aborts the process instead
	return hex.EncodeToString(b[:])
}

// buildRequest wraps records in one ExportLogsServiceRequest.
func buildRequest(res *resourcepb.Resource, recs []*logspb.LogRecord) *collogspb.ExportLogsServiceRequest {
	return &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: res,
		ScopeLogs: []*logspb.ScopeLogs{{
			Scope:      &commonpb.InstrumentationScope{Name: scopeName, Version: SchemaVersion},
			LogRecords: recs,
		}},
	}}}
}

// checkPartial turns a collector's partial rejection into an error: a record
// the collector refused is a record that was not written.
func checkPartial(resp *collogspb.ExportLogsServiceResponse) error {
	ps := resp.GetPartialSuccess()
	if ps == nil || ps.GetRejectedLogRecords() == 0 {
		return nil
	}
	return fmt.Errorf("%w: collector rejected %d record(s): %s", ErrRejected, ps.GetRejectedLogRecords(), ps.GetErrorMessage())
}
