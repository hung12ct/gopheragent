package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

func TestWithUniqueCallIDs(t *testing.T) {
	ok := []PendingToolCall{{ID: "a"}, {ID: "b"}}
	if out, changed := withUniqueCallIDs(ok); changed || &out[0] != &ok[0] {
		t.Fatalf("unique IDs were touched: %+v", out)
	}
	in := []PendingToolCall{{ID: "a"}, {ID: ""}, {ID: "a"}, {ID: ""}, {ID: "b"}}
	out, changed := withUniqueCallIDs(in)
	seen := map[string]bool{"": true}
	for _, c := range out {
		if seen[c.ID] {
			t.Fatalf("ID %q is empty or used twice: %+v", c.ID, out)
		}
		seen[c.ID] = true
	}
	if !changed || out[0].ID == "a" || out[4].ID != "b" || in[0].ID != "a" || in[2].ID != "a" {
		t.Fatalf("out = %+v, in = %+v", out, in)
	}
}

// Two gated calls that the model gave one ID are two approvals, each with its
// own run and result.
func TestSameIDInOneTurn_EachCallHasItsOwnApproval(t *testing.T) {
	ctx := context.Background()
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "x", Name: "wipe", ArgsJSON: `{"path":"tmp"}`},
			{ID: "x", Name: "wipe", ArgsJSON: `{"path":"home"}`},
		}},
		{Content: "done"},
	}}, wipe)
	_, _ = drain(loop.RunText(ctx, "s1", "go"))
	for i, want := range []error{ErrApprovalPending, nil} {
		pending, err := loop.PendingApprovals(ctx, "s1")
		if err != nil || len(pending) != 2-i {
			t.Fatalf("PendingApprovals = %+v, %v; want %d", pending, err, 2-i)
		}
		seq, err := loop.Resume(ctx, "s1", map[string]bool{pending[0].ID: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := drain(seq); !errors.Is(err, want) || wipe.runs.Load() != int32(i+1) {
			t.Fatalf("answer %d: err = %v, runs = %d", i, err, wipe.runs.Load())
		}
	}
	if got := toolReplies(t, sm); len(got) != 2 || got[0].Content != `ran:{"path":"tmp"}` || got[1].Content != `ran:{"path":"home"}` {
		t.Fatalf("results = %+v", got)
	}
}

// sameIDProvider announces a side-effecting call and a read-only one under
// one ID, then answers.
type sameIDProvider struct{ calls int }

func (p *sameIDProvider) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	if p.calls++; p.calls > 1 {
		return LLMResult{Content: "done"}, nil
	}
	calls := []PendingToolCall{{ID: "x", Name: "send", ArgsJSON: `{}`}, {ID: "x", Name: "echo", ArgsJSON: `{"x":1}`}}
	for _, c := range calls {
		ch <- Event(ToolCallReadyEvent{ID: c.ID, Name: c.Name, ArgsJSON: c.ArgsJSON})
	}
	return LLMResult{ToolCalls: calls}, nil
}

// The read-only call runs early. Its result must not stand in for the other
// call that shares its ID.
func TestSameIDInOneTurn_SpeculationIsNotMixedUp(t *testing.T) {
	send := &sideEffectTool{name: "send"}
	loop, sm := setup(&sameIDProvider{}, send, &echoTool{name: "echo"})
	loop.SpeculativeTools = true
	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
		t.Fatal(err)
	}
	if got := toolReplies(t, sm); send.runs.Load() != 1 || len(got) != 2 || got[0].Content != "ran:{}" || got[1].Content == got[0].Content {
		t.Fatalf("send ran %d times, results = %+v", send.runs.Load(), got)
	}
}

// Which of the two calls the reference means is unknown, so the call that
// makes it must not run on a guess.
func TestSameIDInOneTurn_ReferenceToItIsRefused(t *testing.T) {
	read, send := &sideEffectTool{name: "read"}, &sideEffectTool{name: "send"}
	loop, sm := setup(&scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "x", Name: "read", ArgsJSON: `{"k":1}`},
			{ID: "x", Name: "read", ArgsJSON: `{"k":2}`},
			{ID: "y", Name: "send", ArgsJSON: `{"to":"<output_of:x>"}`},
		}},
		{Content: "done"},
	}}, read, send)
	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
		t.Fatal(err)
	}
	got := toolReplies(t, sm)
	if send.runs.Load() != 0 || read.runs.Load() != 2 || len(got) != 3 || !got[2].IsError {
		t.Fatalf("send ran %d times, read %d; results = %+v", send.runs.Load(), read.runs.Load(), got)
	}
}
