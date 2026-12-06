package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// historyProbeTool records, when it runs, whether the stored session already
// holds a result for watchID.
type historyProbeTool struct {
	name    string
	sm      *history.InMemSessionManager
	watchID string
	saw     bool
}

func (t *historyProbeTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{Name: t.name, Description: "probes history", Display: tools.DefaultDisplay(t.name, "probes history")}
}

func (t *historyProbeTool) Execute(ctx context.Context, _ string) (tools.Result, error) {
	msgs, _ := t.sm.History(ctx, "s1")
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == t.watchID {
			t.saw = true
		}
	}
	return tools.Text("probed"), nil
}

// A wave's results are on record before the next wave runs, so a crash in a
// later wave cannot lose work that already happened.
func TestWaves_EarlierWaveSavedBeforeNextRuns(t *testing.T) {
	provider := &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "c1", Name: "echo", ArgsJSON: `"x"`},
			{ID: "c2", Name: "probe", ArgsJSON: `{"after":"<output_of:c1>"}`},
		}},
		{Content: "done"},
	}}
	loop, sm := setup(provider, &echoTool{name: "echo"})
	probe := &historyProbeTool{name: "probe", sm: sm, watchID: "c1"}
	loop.Tools.Register(probe)

	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	if !probe.saw {
		t.Fatal("wave 1's result was not saved before wave 2 ran")
	}
}

func TestPatchDanglingToolCalls_DoesNotClaimTheCallNeverRan(t *testing.T) {
	msgs := patchDanglingToolCalls([]history.Message{
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "send_email"}}},
	})
	got := msgs[len(msgs)-1].Content
	if !strings.Contains(got, "may have run") {
		t.Fatalf("an unanswered call may have run before the interruption; got %q", got)
	}
}
