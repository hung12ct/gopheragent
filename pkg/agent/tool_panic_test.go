package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

type panicTool struct{ echoTool }

func (t *panicTool) Execute(context.Context, string) (tools.Result, error) {
	panic("boom")
}

// A panicking tool must fail its own call, not the process: the wave
// goroutine recovers, the model reads a tool error, and the run answers.
func TestToolPanic_RecoveredAsToolError(t *testing.T) {
	provider := &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{{ID: "c1", Name: "explode", ArgsJSON: `{}`}}},
		{Content: "recovered"},
	}}
	loop, sm := setup(provider, &panicTool{echoTool{name: "explode"}})

	got, err := loop.RunIteration(context.Background(), "s1", "go")
	if err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	if got != "recovered" {
		t.Fatalf("answer = %q, want %q", got, "recovered")
	}
	msgs, _ := sm.History(context.Background(), "s1")
	var toolMsg string
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == "c1" {
			if !m.IsError {
				t.Fatalf("panicked call stored as success: %+v", m)
			}
			toolMsg = m.Content
		}
	}
	if !strings.Contains(toolMsg, "panicked") {
		t.Fatalf("tool result %q does not report the panic", toolMsg)
	}
}

// The speculative path runs tools on its own goroutine; it must recover too.
func TestExecuteTool_RecoversPanic(t *testing.T) {
	_, err := executeTool(context.Background(), &panicTool{echoTool{name: "explode"}}, "explode", `{}`)
	if !errors.Is(err, ErrToolPanicked) || !strings.Contains(err.Error(), "explode") {
		t.Fatalf("err = %v, want a wrapped ErrToolPanicked naming the tool", err)
	}
}
