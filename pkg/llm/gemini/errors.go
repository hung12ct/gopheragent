package gemini

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/llm/internal/retryafter"
	"google.golang.org/genai"
)

// classifyErr tags terminal authentication and configuration failures with
// agent.ErrLLMAuth, RESOURCE_EXHAUSTED (429) with agent.ErrLLMRateLimited
// and UNAVAILABLE (503) with agent.ErrLLMOverloaded, leaving every other
// error untouched.
//
// An invalid key or an unauthorized project fails identically on every
// attempt, so without the tag a retry loop burns a call budget against a
// deterministic config error. Classifying here keeps the SDK dependency
// inside this subpackage: consumers route on the sentinel without linking
// genai.
//
// An error whose details carry a google.rpc.RetryInfo (Gemini's 429s do)
// also gains a RetryAfter() time.Duration method, which the agent's retry
// layer honors.
//
// Returns err unchanged when it is nil or matches none of these, so call
// sites can wrap unconditionally.
func classifyErr(err error) error {
	if err == nil {
		return nil
	}
	var apiErr genai.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	err = retryafter.Wrap(err, retryDelay(apiErr.Details))
	switch apiErr.Code {
	// 401 is a bad or missing key. 403 covers both a key without access to
	// the model and a Vertex project missing the API enablement, which is
	// the more common misconfiguration of the two.
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("gemini: %w: %w", agent.ErrLLMAuth, err)
	case http.StatusBadRequest:
		// A bad key has also been answered as 400 INVALID_ARGUMENT with
		// reason API_KEY_INVALID; it is as terminal as a 401.
		if hasReason(apiErr.Details, "API_KEY_INVALID") {
			return fmt.Errorf("gemini: %w: %w", agent.ErrLLMAuth, err)
		}
	case http.StatusTooManyRequests:
		return fmt.Errorf("gemini: %w: %w", agent.ErrLLMRateLimited, err)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("gemini: %w: %w", agent.ErrLLMOverloaded, err)
	}
	return err
}

// hasReason reports whether a google.rpc.ErrorInfo detail carries reason.
func hasReason(details []map[string]any, reason string) bool {
	for _, d := range details {
		if r, _ := d["reason"].(string); r == reason {
			return true
		}
	}
	return false
}

// retryDelay returns the retryDelay of a google.rpc.RetryInfo detail, or 0.
func retryDelay(details []map[string]any) time.Duration {
	for _, d := range details {
		if t, _ := d["@type"].(string); !strings.HasSuffix(t, "google.rpc.RetryInfo") {
			continue
		}
		if v, ok := d["retryDelay"].(string); ok {
			if delay, err := time.ParseDuration(v); err == nil {
				return delay
			}
		}
	}
	return 0
}

// finishReasonErr returns an *agent.IncompleteResponseError unless the
// generation ended cleanly, mapping Gemini's finish reasons onto the
// provider-neutral classification consumers route on. An empty reason
// means the API never reported one (single-chunk responses on some
// endpoints); it is treated as a clean stop so the default path keeps its
// existing behavior exactly.
func finishReasonErr(r genai.FinishReason) error {
	if r == "" || r == genai.FinishReasonStop || r == genai.FinishReasonUnspecified {
		return nil
	}
	return &agent.IncompleteResponseError{
		Provider: "gemini",
		Reason:   string(r),
		Kind:     incompleteKind(r),
	}
}

// incompleteKind splits Gemini's finish reasons into the length cut that
// may pass on a different attempt and the content policy that will not.
// Reasons that are neither (OTHER, MALFORMED_FUNCTION_CALL, …) stay
// unclassified — the response is still partial, but nothing about the
// reason tells a caller whether to retry.
func incompleteKind(r genai.FinishReason) agent.IncompleteKind {
	switch r {
	case genai.FinishReasonMaxTokens:
		return agent.IncompleteTruncated
	case genai.FinishReasonSafety, genai.FinishReasonRecitation,
		genai.FinishReasonBlocklist, genai.FinishReasonProhibitedContent,
		genai.FinishReasonSPII, genai.FinishReasonLanguage,
		genai.FinishReasonImageSafety, genai.FinishReasonImageProhibitedContent,
		genai.FinishReasonImageRecitation:
		return agent.IncompleteBlocked
	}
	return agent.IncompleteOther
}
