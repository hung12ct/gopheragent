package gemini

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"google.golang.org/genai"
)

func TestClassifyErr_RetryInfoBecomesRetryAfter(t *testing.T) {
	apiErr := genai.APIError{Code: 429, Details: []map[string]any{
		{"@type": "type.googleapis.com/google.rpc.QuotaFailure"},
		{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "13s"},
	}}
	err := classifyErr(fmt.Errorf("stream: %w", apiErr))
	var ra interface{ RetryAfter() time.Duration }
	if !errors.As(err, &ra) || ra.RetryAfter() != 13*time.Second {
		t.Fatalf("want RetryAfter 13s, got %v", err)
	}
	var got genai.APIError
	if !errors.As(err, &got) || got.Code != 429 {
		t.Fatalf("SDK error lost: %v", err)
	}
	if plain := classifyErr(genai.APIError{Code: 500}); errors.As(plain, &ra) {
		t.Fatal("an error without RetryInfo must not claim a delay")
	}
}

func TestClassifyErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"nil", nil, nil},
		{"unauthorized", genai.APIError{Code: 401, Message: "API key not valid"}, agent.ErrLLMAuth},
		{"forbidden covers vertex api not enabled", genai.APIError{Code: 403}, agent.ErrLLMAuth},
		{"rate limited", genai.APIError{Code: 429}, agent.ErrLLMRateLimited},
		{"overloaded", genai.APIError{Code: 503}, agent.ErrLLMOverloaded},
		{"invalid key as 400", genai.APIError{Code: 400, Details: []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "API_KEY_INVALID"}}}, agent.ErrLLMAuth},
		{"other 400 untagged", genai.APIError{Code: 400, Details: []map[string]any{{"reason": "BAD_REQUEST"}}}, nil},
		{"server error untagged", genai.APIError{Code: 500}, nil},
		{"plain error untouched", errors.New("connection reset"), nil},
		{"wrapped 401 still detected", fmt.Errorf("stream: %w", genai.APIError{Code: 401}), agent.ErrLLMAuth},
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
			for _, s := range []error{agent.ErrLLMAuth, agent.ErrLLMRateLimited, agent.ErrLLMOverloaded} {
				if errors.Is(got, s) != (s == tt.want) {
					t.Fatalf("errors.Is(%v) = %v, want tagged %v (err=%v)", s, s != tt.want, tt.want, got)
				}
			}
		})
	}
}
