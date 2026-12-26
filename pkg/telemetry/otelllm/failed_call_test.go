package otelllm_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/telemetry/otelllm"
	"github.com/hung12ct/gopheragent/pkg/telemetry/semconv"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// cutProvider streams chunks and then fails with an empty result, like a
// connection dropped mid-answer.
type cutProvider struct {
	chunks []string
	err    error
}

func (p cutProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- agent.StreamEvent) (agent.LLMResult, error) {
	for _, c := range p.chunks {
		ch <- agent.Event(agent.ContentEvent{Text: c})
	}
	return agent.LLMResult{}, p.err
}

func attrOf(attrs []attribute.KeyValue, key attribute.Key) (attribute.Value, bool) {
	for _, a := range attrs {
		if a.Key == key {
			return a.Value, true
		}
	}
	return attribute.Value{}, false
}

func TestGenerateStream_FailedCallKeepsWhatIsKnown(t *testing.T) {
	sr, _, tp, _ := newRecorders(t)
	cut := cutProvider{chunks: []string{"The answer", " is"}, err: fmt.Errorf("x: %w", agent.ErrLLMOverloaded)}
	p := otelllm.NewProvider(cut, otelllm.WithModel("m"), otelllm.WithTracer(tp.Tracer("t")), otelllm.WithContentCapture(true))

	ch := make(chan agent.StreamEvent, 8)
	if _, err := p.GenerateStream(context.Background(), nil, nil, ch); !errors.Is(err, agent.ErrLLMOverloaded) {
		t.Fatalf("err = %v", err)
	}
	if len(ch) != 2 {
		t.Fatalf("caller received %d events, want 2", len(ch))
	}
	attrs := sr.Ended()[0].Attributes()
	for _, k := range []attribute.Key{semconv.GenAIUsageInputTokens, semconv.GenAIUsageOutputTokens} {
		if v, ok := attrOf(attrs, k); ok {
			t.Errorf("%s = %d for a call that reported no usage", k, v.AsInt64())
		}
	}
	if v, _ := attrOf(attrs, semconv.GenAIOutputMessages); !strings.Contains(v.AsString(), "The answer is") || !strings.Contains(v.AsString(), `"finish_reason":"error"`) {
		t.Errorf("output = %q, want the partial answer", v.AsString())
	}
	if v, _ := attrOf(attrs, semconv.ErrorType); v.AsString() != "overloaded" {
		t.Errorf("error.type = %q, want overloaded", v.AsString())
	}
}

func TestGenerateStream_PartialResultRecordsBilledUsage(t *testing.T) {
	sr, _, tp, _ := newRecorders(t)
	f := &fakeProvider{
		res: agent.LLMResult{Content: "half", Usage: agent.TokenUsage{PromptTokens: 5, TotalTokens: 5}},
		err: &agent.IncompleteResponseError{Provider: "p", Reason: "length", Kind: agent.IncompleteTruncated},
	}
	p := otelllm.NewProvider(f, otelllm.WithTracer(tp.Tracer("t")), otelllm.WithContentCapture(true))
	_, _ = p.GenerateStream(context.Background(), nil, nil, nil)
	attrs := sr.Ended()[0].Attributes()
	if !hasIntAttr(attrs, semconv.GenAIUsageInputTokens, 5) || !hasIntAttr(attrs, semconv.GenAIUsageOutputTokens, 0) {
		t.Errorf("billed usage missing: %v", attrs)
	}
	if v, _ := attrOf(attrs, semconv.GenAIOutputMessages); !strings.Contains(v.AsString(), "half") {
		t.Errorf("output = %q, want the partial answer", v.AsString())
	}
	if v, _ := attrOf(attrs, semconv.ErrorType); v.AsString() != "truncated" {
		t.Errorf("error.type = %q, want truncated", v.AsString())
	}
}

// A reader that left with its ctx must not hang the call.
func TestGenerateStream_CaptureDoesNotBlockOnAGoneReader(t *testing.T) {
	_, _, tp, _ := newRecorders(t)
	p := otelllm.NewProvider(cutProvider{chunks: []string{"a", "b"}, err: context.Canceled}, otelllm.WithTracer(tp.Tracer("t")), otelllm.WithContentCapture(true))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = p.GenerateStream(ctx, nil, nil, make(chan agent.StreamEvent))
}
