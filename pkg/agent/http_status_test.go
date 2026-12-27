package agent

import "testing"

func TestErrorForHTTPStatus(t *testing.T) {
	for status, want := range map[int]error{
		200: nil, 400: nil, 500: nil,
		401: ErrLLMAuth, 403: ErrLLMAuth,
		429: ErrLLMRateLimited,
		503: ErrLLMOverloaded, 529: ErrLLMOverloaded,
	} {
		if got := ErrorForHTTPStatus(status); got != want {
			t.Errorf("%d: got %v, want %v", status, got, want)
		}
	}
}
