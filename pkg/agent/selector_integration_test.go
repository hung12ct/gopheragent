package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// recordingProvider captures the tool names visible to the LLM on each call,
// returning a canned final-answer response so the loop terminates cleanly.
type recordingProvider struct {
	seenToolNames [][]string
	reply         string
}

func (p *recordingProvider) GenerateStream(_ context.Context, _ []history.Message, available *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	names := make([]string, 0)
	for _, t := range available.All() {
		names = append(names, t.Descriptor().Name)
	}
	p.seenToolNames = append(p.seenToolNames, names)
	ch <- Event(ContentEvent{Text: p.reply})
	return LLMResult{Content: p.reply}, nil
}

type keywordEmbed struct{}

func (keywordEmbed) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		t = strings.ToLower(t)
		var v [2]float32
		if strings.Contains(t, "weather") || strings.Contains(t, "forecast") {
			v[0] = 1
		}
		if strings.Contains(t, "order") || strings.Contains(t, "inventory") {
			v[1] = 1
		}
		out[i] = v[:]
	}
	return out, nil
}

func TestAgentLoop_ToolSelector_FiltersPresentedTools(t *testing.T) {
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "get_weather"})
	reg.Register(&echoTool{name: "lookup_order"})
	reg.Register(&echoTool{name: "unrelated_tool"})

	// Override descriptions so the keyword embedder can discriminate.
	descReg := tools.NewRegistry()
	descReg.Register(&descTool{name: "get_weather", desc: "returns the weather forecast"})
	descReg.Register(&descTool{name: "lookup_order", desc: "fetches order details from inventory"})
	descReg.Register(&descTool{name: "unrelated_tool", desc: "does nothing in particular"})

	sel, err := tools.NewSelector(context.Background(), descReg, keywordEmbed{}, 1)
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}

	provider := &recordingProvider{reply: "ok"}
	sm := history.NewInMemSessionManager("sys")
	loop := NewAgentLoop(sm, descReg, provider)
	loop.ToolSelector = sel

	if _, err := loop.RunIteration(context.Background(), "s1", "what's the weather today?"); err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	if len(provider.seenToolNames) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(provider.seenToolNames))
	}
	seen := provider.seenToolNames[0]
	if len(seen) != 1 || seen[0] != "get_weather" {
		t.Fatalf("expected LLM to see only [get_weather], got %v", seen)
	}
}

func TestAgentLoop_NoSelector_SeesAllTools(t *testing.T) {
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "a"})
	reg.Register(&echoTool{name: "b"})
	reg.Register(&echoTool{name: "c"})

	provider := &recordingProvider{reply: "ok"}
	sm := history.NewInMemSessionManager("sys")
	loop := NewAgentLoop(sm, reg, provider)
	// ToolSelector nil by default.

	if _, err := loop.RunIteration(context.Background(), "s1", "hi"); err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	if len(provider.seenToolNames[0]) != 3 {
		t.Fatalf("expected all 3 tools without selector, got %v", provider.seenToolNames[0])
	}
}

type descTool struct {
	name string
	desc string
}

func (t *descTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{
		Name:        t.name,
		Description: t.desc,
		Display:     tools.DefaultDisplay(t.name, t.desc),
	}
}

func (t *descTool) Execute(_ context.Context, _ string) (tools.Result, error) {
	return tools.Result{}, nil
}

type countingEmbed struct {
	keywordEmbed
	calls int
}

func (e *countingEmbed) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls++
	return e.keywordEmbed.Embed(ctx, texts)
}

// toolNameProvider runs scripted turns and records the tools each call offered.
type toolNameProvider struct {
	scriptProvider
	seen []string
}

func (p *toolNameProvider) GenerateStream(ctx context.Context, msgs []history.Message, reg *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	var names []string
	for _, tl := range reg.All() {
		names = append(names, tl.Descriptor().Name)
	}
	p.seen = append(p.seen, strings.Join(names, ","))
	return p.scriptProvider.GenerateStream(ctx, msgs, reg, ch)
}

func TestAgentLoop_ToolSelector_SelectsOncePerRunAndKeepsThePlanTool(t *testing.T) {
	ctx := context.Background()
	provider := &toolNameProvider{scriptProvider: scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{{ID: "p1", Name: ExitPlanModeToolName, ArgsJSON: `{"plan":"- look"}`}}},
		{ToolCalls: []PendingToolCall{{ID: "c1", Name: "get_weather", ArgsJSON: `{}`}}},
		{Content: "sunny"},
	}}}
	loop, _ := setup(provider,
		&descTool{name: "get_weather", desc: "returns the weather forecast"},
		&descTool{name: "lookup_order", desc: "fetches order details"})
	embed := &countingEmbed{}
	sel, err := tools.NewSelector(ctx, loop.Tools, embed, 1)
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	loop.ToolSelector = sel
	loop.SetPlanMode("s1", true)
	loop.ConfirmPlan = func(context.Context, PlanProposal) bool { return true }
	embed.calls = 0

	if _, err := loop.RunIteration(ctx, "s1", "weather?"); err != nil {
		t.Fatalf("run: %v", err)
	}
	want := []string{"exit_plan_mode,get_weather", "get_weather", "get_weather"}
	if strings.Join(provider.seen, "|") != strings.Join(want, "|") {
		t.Fatalf("tools offered = %q, want %q", provider.seen, want)
	}
	if embed.calls != 1 {
		t.Fatalf("query embedded %d times in one run, want 1", embed.calls)
	}
}
