package agent

import (
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

func TestEstimateTokens_CountsParts(t *testing.T) {
	msgs := []history.Message{{Role: "user", Parts: []history.MediaPart{
		history.NewTextPart(strings.Repeat("a", 400)),
		history.NewImagePartURL("image/png", "https://example.com/a.png"),
		history.NewImagePartBytes("image/png", []byte{1, 2, 3}),
	}}}
	if got, want := estimateTokens(msgs), 100+2*imagePartTokens; got != want {
		t.Fatalf("estimate = %d, want %d (text part by length, flat cost per image)", got, want)
	}
}

// Reasoning replayed with a turn is part of the request, so it must be able to
// trip the budget.
func TestEstimateTokens_CountsProviderMeta(t *testing.T) {
	msgs := []history.Message{{Role: "assistant", Content: "done", ProviderMeta: make([]byte, 4000)}}
	if got, want := estimateTokens(msgs), 1+1000; got != want {
		t.Fatalf("estimate = %d, want %d", got, want)
	}
	if d := applyTokenBudget(msgs, 500); d.policy != ContextPolicyBudgetEmergency {
		t.Fatalf("policy = %v, want the emergency prune", d.policy)
	}
}

// Tool definitions ride on every request, so the budget left for messages
// is MaxTokenBudget minus their size; the size is cached per registry and
// recomputed when a tool is registered.
func TestRequestPolicy_SubtractsToolDefinitions(t *testing.T) {
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "a"})
	al := &AgentLoop{Tools: reg, MaxTokenBudget: 10_000}

	one := al.requestPolicy().tokenBudget
	if one >= 10_000 || one <= 0 {
		t.Fatalf("budget with one tool = %d, want 10000 minus its definition", one)
	}
	if again := al.requestPolicy().tokenBudget; again != one {
		t.Fatalf("budget changed between calls: %d then %d", one, again)
	}
	reg.Register(&echoTool{name: "b"})
	if two := al.requestPolicy().tokenBudget; two >= one {
		t.Fatalf("budget with two tools = %d, want less than %d", two, one)
	}
	if got := (&AgentLoop{Tools: reg}).requestPolicy().tokenBudget; got != 0 {
		t.Fatalf("unbudgeted loop got budget %d, want 0", got)
	}
}

func TestRequestPolicy_ToolCacheIsAllocationFree(t *testing.T) {
	reg := tools.NewRegistry()
	reg.Register(&echoTool{name: "a"})
	al := &AgentLoop{Tools: reg, MaxTokenBudget: 10_000}
	_ = al.requestPolicy()
	if allocs := testing.AllocsPerRun(100, func() { _ = al.requestPolicy() }); allocs != 0 {
		t.Fatalf("cached tool-definition estimate allocated %.0f times", allocs)
	}
}

// Over budget, images in old messages give way to a text note; the newest
// message keeps its images.
func TestApplyTokenBudget_EmergencyDropsOldImages(t *testing.T) {
	img := history.NewImagePartURL("image/png", "https://example.com/a.png")
	msgs := []history.Message{
		{Role: "user", Content: "look", Parts: []history.MediaPart{history.NewTextPart("x"), img, img}},
		{Role: "assistant", Content: "a cat"},
		{Role: "user", Content: "and this", Parts: []history.MediaPart{img}},
	}
	d := applyTokenBudget(msgs, 2000)
	old := d.messages[0].Parts
	if len(old) != 3 || old[0].Type != history.PartText || old[1].Type != history.PartText || old[2].Type != history.PartText {
		t.Fatalf("old message parts = %+v, want the images replaced by text notes", old)
	}
	if d.messages[2].Parts[0].Type != history.PartImage {
		t.Fatal("the newest message lost its image")
	}
	if msgs[0].Parts[1].Type != history.PartImage {
		t.Fatal("dropping images wrote through to stored history")
	}
	if len(d.changes) != 1 || d.changes[0].Reason != ContextChangeImagesDropped || d.changes[0].Index != 0 {
		t.Fatalf("changes = %+v, want one images-dropped at index 0", d.changes)
	}
}
