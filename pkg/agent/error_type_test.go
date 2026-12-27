package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

func TestErrorType(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{fmt.Errorf("x: %w", context.DeadlineExceeded), "timeout"},
		{fmt.Errorf("x: %w", tools.ErrTimeout), "timeout"},
		{&LLMFailureError{Cause: fmt.Errorf("y: %w", ErrLLMRateLimited)}, "rate_limited"},
		{&IncompleteResponseError{Kind: IncompleteBlocked}, "content_blocked"},
		{fmt.Errorf("a: %w", fmt.Errorf("b: %w", &fs.PathError{Err: errors.New("secret")})), "*fs.PathError"},
		{errors.New("no user alice@example.com"), "*errors.errorString"},
	} {
		if got := ErrorType(tc.err); got != tc.want {
			t.Errorf("ErrorType(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
