package anthropic

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/hung12ct/gopheragent/pkg/agent"
)

func TestClassifyErr_OverloadAndRateLimit(t *testing.T) {
	tests := []struct {
		err  error
		want error
	}{
		{&anthropic.Error{StatusCode: 429}, agent.ErrLLMRateLimited},
		{&anthropic.Error{StatusCode: 529}, agent.ErrLLMOverloaded},
		{errors.New(streamErrPrefix + `{"type":"error","error":{"type":"overloaded_error"}}`), agent.ErrLLMOverloaded},
		{errors.New(streamErrPrefix + `{"type":"error","error":{"type":"rate_limit_error"}}`), agent.ErrLLMRateLimited},
	}
	for _, tt := range tests {
		got := classifyErr(tt.err)
		if !errors.Is(got, tt.want) || !errors.Is(got, tt.err) {
			t.Fatalf("classifyErr(%v) = %v, want %v wrapping the original", tt.err, got, tt.want)
		}
	}
	for _, plain := range []error{
		errors.New(streamErrPrefix + `{"type":"error","error":{"type":"api_error"}}`),
		errors.New(streamErrPrefix + `not json`),
	} {
		if got := classifyErr(plain); got != plain {
			t.Fatalf("unclassified stream error must be returned unchanged, got %v", got)
		}
	}
}

// A 429 with Retry-After surfaces the delay through RetryAfter(), with the
// sentinel and the SDK error still reachable.
func TestGenerateStream_StatusErrorCarriesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "4")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	}))
	t.Cleanup(srv.Close)
	client := anthropic.NewClient(option.WithAPIKey("k"), option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))
	p := &Provider{client: &client, model: "claude-test", MaxTokens: 1024}

	_, _, err := runStream(t, p)
	var ra interface{ RetryAfter() time.Duration }
	if !errors.As(err, &ra) || ra.RetryAfter() != 4*time.Second {
		t.Fatalf("want RetryAfter 4s, got %v", err)
	}
	var apiErr *anthropic.Error
	if !errors.Is(err, agent.ErrLLMRateLimited) || !errors.As(err, &apiErr) {
		t.Fatalf("sentinel or SDK error lost: %v", err)
	}
}

func TestClassifyErr(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr bool // expect agent.ErrLLMAuth in the chain
	}{
		{"nil", nil, false},
		{"unauthorized", &anthropic.Error{StatusCode: 401}, true},
		{"forbidden", &anthropic.Error{StatusCode: 403}, true},
		{"rate limited stays retryable", &anthropic.Error{StatusCode: 429}, false},
		{"server error stays retryable", &anthropic.Error{StatusCode: 500}, false},
		{"bad request is not auth", &anthropic.Error{StatusCode: 400}, false},
		{"plain error untouched", errors.New("connection reset"), false},
		{"wrapped 401 still detected", fmt.Errorf("stream: %w", &anthropic.Error{StatusCode: 401}), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyErr(tt.err)
			if tt.err == nil {
				if got != nil {
					t.Fatalf("nil must stay nil, got %v", got)
				}
				return
			}
			if errors.Is(got, agent.ErrLLMAuth) != tt.wantErr {
				t.Fatalf("errors.Is(ErrLLMAuth) = %v, want %v (err=%v)", !tt.wantErr, tt.wantErr, got)
			}
			// The original error must stay reachable either way.
			if !errors.Is(got, tt.err) && got != tt.err {
				t.Fatalf("original error lost: %v", got)
			}
		})
	}
}
