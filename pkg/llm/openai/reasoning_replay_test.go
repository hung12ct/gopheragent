package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
)

// reasoningServer answers every request with one answer whose reasoning is
// in field, and decodes the last request's messages into *msgs.
func reasoningServer(t *testing.T, field string, msgs *[]map[string]any) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		*msgs = req.Messages
		fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"content":null,%q:"let me "}}]}`+"\n\n", field)
		fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"content":null,%q:"think"}}]}`+"\n\n", field)
		_, _ = io.WriteString(w, helloChunk+stopChunk+"data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	p, err := NewCompat("", "m", srv.URL+"/v1")
	if err != nil {
		t.Fatalf("NewCompat: %v", err)
	}
	return p
}

func thoughtText(events []agent.StreamEvent) string {
	var s string
	for _, ev := range events[1:] { // the first is the adapter's own notice
		if th, ok := ev.Payload.(agent.ThoughtEvent); ok {
			s += th.Message
		}
	}
	return s
}

func replay(t *testing.T, p *Provider, meta []byte) {
	t.Helper()
	ch := make(chan agent.StreamEvent, 16)
	_, err := p.GenerateStream(context.Background(), []history.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", Content: "hello", ProviderMeta: meta},
		{Role: "user", Content: "again"},
	}, nil, ch)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
}

// DeepSeek's thinking models refuse a request with tools that leaves out the
// reasoning_content of an earlier turn.
func TestReasoningContent_StreamedAndReplayed(t *testing.T) {
	var sent []map[string]any
	p := reasoningServer(t, "reasoning_content", &sent)
	res, events, err := runStream(t, p)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if got := thoughtText(events); got != "let me think" || res.Content != "hello" {
		t.Fatalf("thoughts %q, content %q; want reasoning apart from the answer", got, res.Content)
	}
	replay(t, p, res.ProviderMeta)
	if got := sent[1]["reasoning_content"]; got != "let me think" {
		t.Fatalf("replayed reasoning_content = %v, want it unchanged", got)
	}
}

// Other endpoints refuse the field, so it goes back only where it came from.
func TestReasoningContent_NotSentElsewhere(t *testing.T) {
	var sent []map[string]any
	res, _, err := runStream(t, reasoningServer(t, "reasoning_content", &sent))
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	for name, meta := range map[string][]byte{
		"another endpoint": res.ProviderMeta,
		"another adapter":  []byte(`{"anthropic_thinking":[{"type":"thinking"}]}`),
		"not json":         []byte("sig"),
	} {
		t.Run(name, func(t *testing.T) {
			replay(t, reasoningServer(t, "reasoning_content", &sent), meta)
			if got, ok := sent[1]["reasoning_content"]; ok {
				t.Fatalf("reasoning_content = %v, want it absent", got)
			}
		})
	}
}

// Endpoints that stream "reasoning" do not take reasoning_content back.
func TestReasoning_StreamedNotReplayed(t *testing.T) {
	var sent []map[string]any
	p := reasoningServer(t, "reasoning", &sent)
	res, events, err := runStream(t, p)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if got := thoughtText(events); got != "let me think" || res.ProviderMeta != nil {
		t.Fatalf("thoughts %q, meta %q; want the reasoning and no meta", got, res.ProviderMeta)
	}
}

func TestReasoning_UnexpectedShapeIsIgnored(t *testing.T) {
	p := streamProvider(t, `{"choices":[{"index":0,"delta":{"content":"hello","reasoning":{"text":"x"}},"finish_reason":"stop"}]}`)
	res, _, err := runStream(t, p)
	if err != nil || res.Content != "hello" {
		t.Fatalf("content %q, err %v; want hello and no error", res.Content, err)
	}
}
