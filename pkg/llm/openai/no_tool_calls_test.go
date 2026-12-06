package openai

import (
	"context"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/toolsfake"
)

// WithNoToolCalls forbids calls with tool_choice "none" while the tools
// stay declared, so the cached prefix is unchanged.
func TestGenerateStream_NoToolCalls(t *testing.T) {
	reg := tools.NewRegistry()
	reg.Register(toolsfake.NewTool("lookup"))
	send := func(ctx context.Context) map[string]any {
		return captureOpenAIRequest(t, func(p *Provider) {
			_, _ = p.GenerateStream(ctx, []history.Message{{Role: "user", Content: "hi"}}, reg, make(chan agent.StreamEvent, 64))
		})
	}
	req := send(agent.WithNoToolCalls(context.Background()))
	if tl, _ := req["tools"].([]any); req["tool_choice"] != "none" || len(tl) != 1 {
		t.Fatalf("tool_choice = %v with tools %v, want none with the tool still declared", req["tool_choice"], req["tools"])
	}
	if req := send(context.Background()); req["tool_choice"] != nil {
		t.Fatalf("tool_choice = %v on a normal call, want it unset", req["tool_choice"])
	}
}
