package agent

import (
	"context"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// preambleProvider streams "Let me compute." alongside a tool call, then
// answers.
type preambleProvider struct{ calls int }

func (p *preambleProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.calls++
	if p.calls == 1 {
		ch <- Event(ContentEvent{Text: "Let me compute."})
		return LLMResult{Content: "Let me compute.", ToolCalls: []PendingToolCall{{ID: "c1", Name: "calc", ArgsJSON: `{}`}}}, nil
	}
	ch <- Event(ContentEvent{Text: "It is 42."})
	return LLMResult{Content: "It is 42."}, nil
}

type inlineTool struct{ echoTool }

func (t *inlineTool) Descriptor() tools.ToolDescriptor {
	d := t.echoTool.Descriptor()
	d.Inline = true
	return d
}

func TestRunIteration_ReturnsOnlyTheFinalResponse(t *testing.T) {
	loop, _ := setup(&preambleProvider{}, &echoTool{name: "calc"})
	got, err := loop.RunIteration(context.Background(), "s1", "what is 6*7?")
	if err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	if got != "It is 42." {
		t.Fatalf("got %q, want only the final response's text", got)
	}
}

func TestRunIteration_ExcludesInlineToolOutput(t *testing.T) {
	loop, _ := setup(&preambleProvider{}, &inlineTool{echoTool{name: "calc"}})
	got, err := loop.RunIteration(context.Background(), "s1", "draw it")
	if err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	if got != "It is 42." {
		t.Fatalf("got %q, want the final response without inline tool output", got)
	}
	var inline bool
	loop, _ = setup(&preambleProvider{}, &inlineTool{echoTool{name: "calc"}})
	for _, ev := range drainEvents(t, loop, "s1", "draw it") {
		if p, ok := ev.Payload.(ContentEvent); ok && p.Inline {
			inline = true
		}
	}
	if !inline {
		t.Fatal("inline tool output must stream as a ContentEvent marked Inline")
	}
}
