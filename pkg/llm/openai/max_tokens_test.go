package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/sashabaranov/go-openai"
)

func TestSetMaxTokens(t *testing.T) {
	for _, tt := range []struct {
		endpoint     string
		model        string
		n, old, want int
	}{
		{"", "gpt-4o", 7, 0, 7},
		{"https://api.openai.com/v1", "gpt-4o", 7, 0, 7},
		{"https://gateway.example/v1", "gpt-4o", 7, 7, 0},
		{"https://gateway.example/v1", "gpt-5-mini", 7, 0, 7},
		{"https://gateway.example/v1", "openai/gpt-5-mini", 7, 7, 0},
		{"https://gateway.example/v1", "o3", 7, 0, 7},
		{"", "gpt-4o", 0, 0, 0},
	} {
		req := openai.ChatCompletionRequest{Model: tt.model}
		setMaxTokens(&req, tt.endpoint, tt.n)
		if req.MaxTokens != tt.old || req.MaxCompletionTokens != tt.want {
			t.Errorf("%q %s: max_tokens %d, max_completion_tokens %d", tt.endpoint, tt.model, req.MaxTokens, req.MaxCompletionTokens)
		}
	}
}

func TestWithMaxTokens_Responses(t *testing.T) {
	s := newResponsesServer(t, sse(completed), sse(completed))
	for _, opts := range [][]Option{{WithMaxTokens(7)}, nil} {
		if _, _, err := generate(t, s.provider(t, opts...), context.Background(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.reqs[0]["max_output_tokens"]; got != 7.0 {
		t.Fatalf("max_output_tokens = %v, want 7", got)
	}
	if got, ok := s.reqs[1]["max_output_tokens"]; ok {
		t.Fatalf("max_output_tokens = %v sent without the option", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Through every route the cap must reach the wire in the right field and come
// back on the event that reports it was hit.
func TestWithMaxTokens_OnTheWire(t *testing.T) {
	const chatBody = helloChunk + `data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n"
	responsesBody := sse(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`)
	base := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = base })
	for _, tt := range []struct {
		model, url, field, body string
	}{
		{"gpt-4o", "", "max_completion_tokens", chatBody},
		{"gpt-6-luna", "", "max_output_tokens", responsesBody},
		{"m", "https://gateway.example/v1", "max_tokens", chatBody},
		{"gpt-5-mini", "https://gateway.example/v1", "max_completion_tokens", chatBody},
	} {
		var req map[string]any
		http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_ = json.NewDecoder(r.Body).Decode(&req)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tt.body)), Request: r}, nil
		})
		opts := []Option{WithMaxTokens(7)}
		if tt.url != "" {
			opts = append(opts, WithBaseURL(tt.url))
		}
		p, err := New("k", tt.model, opts...)
		if err != nil {
			t.Fatal(err)
		}
		_, evs, err := generate(t, p, context.Background(), nil)
		if !errors.Is(err, agent.ErrLLMTruncated) {
			t.Fatalf("%s: err = %v", tt.model, err)
		}
		for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
			if got, sent := req[field]; sent != (field == tt.field) || sent && got != 7.0 {
				t.Errorf("%s at %q: %s = %v", tt.model, tt.url, field, got)
			}
		}
		limit := 0
		for _, ev := range evs {
			if l, ok := ev.Payload.(agent.LimitExhaustedEvent); ok {
				limit = l.Limit
			}
		}
		if limit != 7 {
			t.Errorf("%s: event limit = %d, want 7", tt.model, limit)
		}
	}
}
