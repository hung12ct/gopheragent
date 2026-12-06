package openai

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/sashabaranov/go-openai"
)

// classifyErr tags terminal authentication and configuration failures with
// agent.ErrLLMAuth, a rate limit (429) with agent.ErrLLMRateLimited and an
// overloaded backend (503) with agent.ErrLLMOverloaded, leaving every other
// error untouched. A 429 for an exhausted quota (insufficient_quota) is a
// billing state no retry fixes, so it is tagged ErrLLMAuth instead.
//
// An invalid key fails identically on every attempt, so without the tag a
// retry loop burns a call budget against a deterministic config error and
// reports it as a flaky backend. Classifying here keeps the SDK dependency
// inside this subpackage: consumers route on the sentinel without linking
// go-openai.
//
// Returns err unchanged when it is nil or matches none of these, so call
// sites can wrap unconditionally.
func classifyErr(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *openai.APIError
	if errors.As(err, &apiErr) {
		// Compat endpoints (Ollama, Groq, vLLM) frequently return the code
		// without a usable HTTP status, so check it first rather than
		// misclassifying a genuine auth failure as transient.
		if code, ok := apiErr.Code.(string); ok {
			switch code {
			case "invalid_api_key", "account_deactivated", "insufficient_quota":
				return fmt.Errorf("openai: %w: %w", agent.ErrLLMAuth, err)
			}
		}
		return classifyStatus(apiErr.HTTPStatusCode, err)
	}
	var reqErr *openai.RequestError
	if errors.As(err, &reqErr) {
		return classifyStatus(reqErr.HTTPStatusCode, err)
	}
	return err
}

// classifyStatus tags err by its HTTP status. 401 is a bad or missing key;
// 403 is a key that authenticates but lacks access to the model or
// project; both are deterministic.
func classifyStatus(status int, err error) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("openai: %w: %w", agent.ErrLLMAuth, err)
	case http.StatusTooManyRequests:
		return fmt.Errorf("openai: %w: %w", agent.ErrLLMRateLimited, err)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("openai: %w: %w", agent.ErrLLMOverloaded, err)
	}
	return err
}

// finishReasonErr returns an *agent.IncompleteResponseError unless the
// generation ended cleanly, mapping OpenAI's finish reasons onto the
// provider-neutral classification consumers route on.
//
// "stop", "tool_calls", and "function_call" are complete responses; an
// empty or "null" reason means the API never reported one, which is
// treated as a clean stop so the default path is unchanged.
func finishReasonErr(r openai.FinishReason) error {
	var kind agent.IncompleteKind
	switch r {
	case "", openai.FinishReasonNull, openai.FinishReasonStop,
		openai.FinishReasonToolCalls, openai.FinishReasonFunctionCall:
		return nil
	case openai.FinishReasonLength:
		kind = agent.IncompleteTruncated
	case openai.FinishReasonContentFilter:
		kind = agent.IncompleteBlocked
	default:
		// Compat backends (Ollama, Groq, vLLM) invent their own reasons.
		// Unknown means the response is not a documented clean stop, so
		// report it as partial rather than assume it finished.
		kind = agent.IncompleteOther
	}
	return &agent.IncompleteResponseError{Provider: "openai", Reason: string(r), Kind: kind}
}
