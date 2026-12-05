package anthropic

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/llm/internal/retryafter"
)

// classifyErr tags terminal authentication and configuration failures with
// agent.ErrLLMAuth, and overload and rate-limit responses with
// agent.ErrLLMOverloaded / agent.ErrLLMRateLimited, leaving every other
// error untouched.
//
// The distinction matters to callers, not to us: an invalid key fails the
// same way on every attempt, so a retry loop burns a call budget for nothing
// and reports a config problem as a flaky backend. Classifying here rather
// than in pkg/agent is what keeps the SDK dependency inside this
// subpackage — the consumer routes on the sentinel without linking
// anthropic's SDK.
//
// A status error whose response carries Retry-After also gains a
// RetryAfter() time.Duration method, which the agent's retry layer honors.
//
// Returns err unchanged when it is nil or matches none of these, so call
// sites can wrap unconditionally.
func classifyErr(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		return classifyStreamErr(err)
	}
	if apiErr.Response != nil {
		err = retryafter.Wrap(err, retryafter.FromHeader(apiErr.Response.Header, time.Now()))
	}
	switch apiErr.StatusCode {
	// 401 is a bad or missing key; 403 is a key that authenticates but is
	// not permitted this model or project. Both are deterministic, so both
	// belong on the do-not-retry side.
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("anthropic: %w: %w", agent.ErrLLMAuth, err)
	case http.StatusTooManyRequests:
		return fmt.Errorf("anthropic: %w: %w", agent.ErrLLMRateLimited, err)
	case statusOverloaded:
		return fmt.Errorf("anthropic: %w: %w", agent.ErrLLMOverloaded, err)
	}
	return err
}

// statusOverloaded is Anthropic's non-standard "overloaded" HTTP status.
const statusOverloaded = 529

// streamErrPrefix is how the SDK reports an error event sent inside a 200
// stream: a plain fmt error carrying the event's raw JSON, not an
// *anthropic.Error.
const streamErrPrefix = "received error while streaming: "

// classifyStreamErr tags an in-stream overloaded_error or rate_limit_error
// event. Anything it cannot parse is returned unchanged.
func classifyStreamErr(err error) error {
	data, ok := strings.CutPrefix(err.Error(), streamErrPrefix)
	if !ok {
		return err
	}
	var ev struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(data), &ev) != nil {
		return err
	}
	switch ev.Error.Type {
	case "overloaded_error":
		return fmt.Errorf("anthropic: %w: %w", agent.ErrLLMOverloaded, err)
	case "rate_limit_error":
		return fmt.Errorf("anthropic: %w: %w", agent.ErrLLMRateLimited, err)
	}
	return err
}

// stopReasonContextWindow is the stop reason for a response cut because the
// conversation filled the context window; SDK v1.27 has no constant for it.
const stopReasonContextWindow anthropic.StopReason = "model_context_window_exceeded"

// stopReasonErr returns an *agent.IncompleteResponseError unless the
// generation ended cleanly, mapping Anthropic's stop reasons onto the
// provider-neutral classification consumers route on.
//
// "end_turn", "stop_sequence", and "tool_use" are complete responses.
// "pause_turn" is also complete — a long-running server tool asked the
// caller to continue the turn, and the content so far is intact. An empty
// reason returns nil here; the stream reader reports a stream that ended
// without one as io.ErrUnexpectedEOF before calling this.
func stopReasonErr(r anthropic.StopReason) error {
	var kind agent.IncompleteKind
	switch r {
	case "", anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence,
		anthropic.StopReasonToolUse, anthropic.StopReasonPauseTurn:
		return nil
	case anthropic.StopReasonMaxTokens:
		kind = agent.IncompleteTruncated
	case anthropic.StopReasonRefusal:
		kind = agent.IncompleteBlocked
	case stopReasonContextWindow:
		kind = agent.IncompleteContextWindow
	default:
		kind = agent.IncompleteOther
	}
	return &agent.IncompleteResponseError{Provider: "anthropic", Reason: string(r), Kind: kind}
}
