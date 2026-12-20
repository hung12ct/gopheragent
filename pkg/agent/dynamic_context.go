package agent

import (
	"context"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// DynamicContextFunc returns per-request text to append to the message list
// at LLM-call time. Return "" to skip. The returned text is NOT persisted to
// session history — distinguishing this from mutating SessionManager.SystemPrompt.
//
// Typical use cases: today's date, per-session feature flags, dynamic RAG
// snippets, per-org prompt variants.
//
// Hot-path warning: called once per LLM request — every ReAct iteration
// within a single turn, every retry attempt of it, and every Reflect
// critique round (whose request is built the same way, so it carries the
// context the answer was written with; the critique prompt follows the
// dynamic message). Do no
// synchronous I/O here — close over pre-computed state or cache externally
// with a TTL. A function that does a DB round trip will multiply per-turn
// latency by the iteration count.
//
// Stability: callers should return values that are stable across the
// iterations of a single user turn. A timestamp that changes every second
// defeats prompt caching and can confuse the model across tool-call rounds.
//
// Prompt-cache placement: the text is appended as a NEW message at the tail
// of the message list, not inserted into the system message. This keeps the
// historical prefix (system + persisted turns) byte-identical across dynamic
// changes, so an Anthropic CacheHint on the last persisted user message
// stays valid regardless of how often the dynamic text rotates. The dynamic
// tail itself is fresh on every call, which is the correct behavior — fresh
// content was never going to be cached anyway.
//
// Sub-agent scope: DynamicContext is per-AgentLoop, but the parent loop
// installs its DynamicContext on the per-tool context.Context before each
// tool invocation (see loop_execute.go). Sub-agent tools (CallSQLAgentTool,
// CallSubAgentTool) read it via DynamicContextFuncFromContext and wire it
// onto their worker loop, so time-sensitive context like "today is …"
// flows down through agent hierarchies without requiring callers to set it
// on every nested loop manually.
type DynamicContextFunc func(ctx context.Context, sessionKey string) string

// dynamicContextFuncKey is the unexported context key used to ferry a
// DynamicContextFunc from a parent agent loop down to sub-agent tools.
type dynamicContextFuncKey struct{}

// WithDynamicContextFunc returns a derived ctx that carries fn so that any
// downstream sub-agent tool can recover it via DynamicContextFuncFromContext
// and install it on its worker loop. A nil fn returns ctx unchanged so this
// is zero-cost when the parent loop has no DynamicContext configured.
func WithDynamicContextFunc(ctx context.Context, fn DynamicContextFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, dynamicContextFuncKey{}, fn)
}

// bindSessionKey returns fn called with sessionKey whatever key it is given,
// or nil for a nil fn. A worker loop inheriting the func calls it with its
// own made-up session key; bound to the user's key, a func that looks the
// user up by session still finds them inside a sub-agent or async worker,
// at any nesting depth (the innermost binding is the user's).
func bindSessionKey(fn DynamicContextFunc, sessionKey string) DynamicContextFunc {
	if fn == nil {
		return nil
	}
	return func(ctx context.Context, _ string) string { return fn(ctx, sessionKey) }
}

// DynamicContextFuncFromContext returns the DynamicContextFunc stamped onto
// ctx by the parent loop, or nil if none is present. Sub-agent tools call
// this immediately after constructing their worker AgentLoop and assign the
// result to workerLoop.DynamicContext.
func DynamicContextFuncFromContext(ctx context.Context) DynamicContextFunc {
	if v, ok := ctx.Value(dynamicContextFuncKey{}).(DynamicContextFunc); ok {
		return v
	}
	return nil
}

// dynamicContextSentinel opens the injected block, so the request
// invariant can tell the declared injection from content no re-derivation
// accounts for. The sentinel is an HTML comment so it is inert to any LLM
// that surfaces it verbatim.
const dynamicContextSentinel = "<!-- dynamic-context -->"

// withDynamicContext returns msgs augmented with the dynamic context block
// when AgentLoop.DynamicContext is set and returns a non-empty string. The
// addition is appended as a new user-role message at the tail, which keeps
// the historical prefix byte-identical across turns so prompt-cache hits
// survive dynamic-text rotation. Input slice is never mutated.
//
// It injects at most once by construction: every request, retries
// included, is built afresh from the derived history, which never carries
// the injection. No content scan, so stored text that quotes the sentinel
// cannot switch the injection off.
func (al *AgentLoop) withDynamicContext(ctx context.Context, sessionKey string, msgs []history.Message) []history.Message {
	if al.DynamicContext == nil {
		return msgs
	}
	addition := al.DynamicContext(ctx, sessionKey)
	if addition == "" {
		return msgs
	}
	tagged := dynamicContextSentinel + "\n" + addition
	out := make([]history.Message, len(msgs), len(msgs)+1)
	copy(out, msgs)
	return append(out, history.Message{Role: "user", Content: tagged})
}
