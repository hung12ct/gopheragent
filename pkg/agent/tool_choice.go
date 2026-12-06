package agent

import "context"

type noToolCallsKey struct{}

// WithNoToolCalls marks the LLM call made with ctx as one that must answer
// in text: providers keep declaring the tools, so the request prefix (and
// its prompt cache) is unchanged and the model can still read its earlier
// calls, but they forbid calling any (Anthropic tool_choice none, OpenAI
// tool_choice "none", Gemini function-calling mode NONE). The loop uses it
// for the closing call after MaxToolCallsPerRun is spent.
func WithNoToolCalls(ctx context.Context) context.Context {
	return context.WithValue(ctx, noToolCallsKey{}, true)
}

// NoToolCallsFromContext reports whether WithNoToolCalls marked ctx.
// Providers read it when building the request.
func NoToolCallsFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(noToolCallsKey{}).(bool)
	return v
}
