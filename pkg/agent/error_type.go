package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

// errorTypes maps the errors this module classifies onto stable labels, the
// most specific first: a timed-out call may match a wider class as well.
var errorTypes = []struct {
	err   error
	label string
}{
	{tools.ErrTimeout, "timeout"},
	{context.DeadlineExceeded, "timeout"},
	{context.Canceled, "cancelled"},
	{ErrContextCancelled, "cancelled"},
	{ErrToolPanicked, "panic"},
	{ErrLLMAuth, "auth"},
	{ErrLLMRateLimited, "rate_limited"},
	{ErrLLMOverloaded, "overloaded"},
	{ErrLLMTruncated, "truncated"},
	{ErrLLMContentBlocked, "content_blocked"},
	{ErrLLMContextWindow, "context_window"},
	{ErrUnrenderablePart, "unrenderable_part"},
	{tools.ErrUser, "user_error"},
	{tools.ErrTransient, "transient"},
	{tools.ErrPermanent, "permanent"},
}

// ErrorType names err's class for telemetry and audit records: a stable label
// ("timeout", "rate_limited", ...) for an error this module classifies, else
// the Go type of the innermost error ("*net.OpError"). It never contains the
// error's text, which may quote a caller's arguments or a backend's answer.
// Returns "" for nil.
func ErrorType(err error) string {
	if err == nil {
		return ""
	}
	for _, t := range errorTypes {
		if errors.Is(err, t.err) {
			return t.label
		}
	}
	// Wrappers from fmt say nothing about the failure; stop at the first
	// type that does.
	for {
		name := fmt.Sprintf("%T", err)
		next := errors.Unwrap(err)
		if next == nil || !strings.HasPrefix(name, "*fmt.") {
			return name
		}
		err = next
	}
}
