package agent

import (
	"context"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// readyLLM announces its one call while streaming, then answers.
type readyLLM struct{ asked bool }

func (l *readyLLM) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	if l.asked {
		return LLMResult{Content: "done"}, nil
	}
	l.asked = true
	ch <- Event(ToolCallReadyEvent{ID: "c1", Name: "look", ArgsJSON: "{}"})
	return LLMResult{ToolCalls: []PendingToolCall{{ID: "c1", Name: "look", ArgsJSON: "{}"}}}, nil
}

type callIDTool struct{ saw string }

func (*callIDTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{Name: "look", ReadOnly: true}
}

func (c *callIDTool) Execute(ctx context.Context, _ string) (tools.Result, error) {
	c.saw = tools.ToolCallIDFromContext(ctx)
	return tools.Text("ok"), nil
}

func TestSpeculatedToolRunsUnderItsCallID(t *testing.T) {
	tool := &callIDTool{}
	reg := tools.NewRegistry()
	if err := reg.Register(tool); err != nil {
		t.Fatal(err)
	}
	loop := New(history.NewInMemSessionManager("s"), reg, &readyLLM{})
	loop.SpeculativeTools = true
	var announced ToolCallEvent
	for ev := range loop.RunText(context.Background(), "s1", "go") {
		if p, ok := ev.Payload.(ToolCallEvent); ok {
			announced = p
		}
	}
	if !announced.Reused {
		t.Fatal("the call was not speculated")
	}
	if tool.saw == "" || tool.saw != announced.ID {
		t.Fatalf("tool ran under %q, announced as %q", tool.saw, announced.ID)
	}
}
