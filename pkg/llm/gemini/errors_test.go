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
		name    string
		err     error
		wantErr bool
	}{
		{"nil", nil, false},
		{"unauthorized", genai.APIError{Code: 401, Message: "API key not valid"}, true},
		{"forbidden covers vertex api not enabled", genai.APIError{Code: 403}, true},
		{"rate limited stays retryable", genai.APIError{Code: 429}, false},
		{"server error stays retryable", genai.APIError{Code: 500}, false},
		{"plain error untouched", errors.New("connection reset"), false},
		{"wrapped 401 still detected", fmt.Errorf("stream: %w", genai.APIError{Code: 401}), true},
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
		})
	}
}
