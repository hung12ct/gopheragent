package openai

import (
	"errors"
	"fmt"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/sashabaranov/go-openai"
)

func TestClassifyErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"nil", nil, nil},
		{"unauthorized", &openai.APIError{HTTPStatusCode: 401}, agent.ErrLLMAuth},
		{"forbidden", &openai.APIError{HTTPStatusCode: 403}, agent.ErrLLMAuth},
		{"rate limited", &openai.APIError{HTTPStatusCode: 429}, agent.ErrLLMRateLimited},
		{"quota exhausted is not transient", &openai.APIError{HTTPStatusCode: 429, Code: "insufficient_quota"}, agent.ErrLLMAuth},
		{"overloaded", &openai.APIError{HTTPStatusCode: 503}, agent.ErrLLMOverloaded},
		{"server error untagged", &openai.APIError{HTTPStatusCode: 500}, nil},
		{"plain error untouched", errors.New("connection reset"), nil},
		{"wrapped 401 still detected", fmt.Errorf("stream: %w", &openai.APIError{HTTPStatusCode: 401}), agent.ErrLLMAuth},
		// Compat backends often omit a usable HTTP status; the code is the
		// only signal, so falling back to it avoids misreporting a
		// deterministic auth failure as transient.
		{"compat code without status", &openai.APIError{Code: "invalid_api_key"}, agent.ErrLLMAuth},
		{"unrelated code without status", &openai.APIError{Code: "context_length_exceeded"}, nil},
		{"request error 401", &openai.RequestError{HTTPStatusCode: 401}, agent.ErrLLMAuth},
		{"request error 429", &openai.RequestError{HTTPStatusCode: 429}, agent.ErrLLMRateLimited},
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
