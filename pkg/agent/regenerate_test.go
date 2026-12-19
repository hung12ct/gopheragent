package agent

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/memory"
)

// drainSeq collects every event from seq. Helper for Regenerate / Continue
// tests that assert on the full transcript.
func drainSeq(seq iter.Seq[StreamEvent]) []StreamEvent {
	var out []StreamEvent
	for ev := range seq {
		out = append(out, ev)
	}
	return out
}

func TestRegenerate_ReplaysLastUserAndEmitsTransitionFrame(t *testing.T) {
	// Seed a completed turn the user wants to redo. The second scripted turn
	// is the new answer the regenerated run should produce.
	provider := &scriptProvider{turns: []LLMResult{
		{Content: "first answer"},
		{Content: "regenerated answer"},
	}}
	loop, sm := setup(provider)

	// Turn 1 — runs and persists [system, user, assistant].
	if _, err := loop.RunIteration(context.Background(), "s1", "tell me a joke"); err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	before, _ := sm.History(context.Background(), "s1")
	if got := len(before); got != 3 {
		t.Fatalf("expected 3 seeded messages, got %d: %+v", got, before)
	}

	// Regenerate must rewind to [system, user] (the user message stays in
	// the truncated prefix because the loop re-appends it).
	seq, err := loop.Regenerate(context.Background(), "s1")
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	events := drainSeq(seq)

	// First frame must be EventTypeRegenerated.
	if len(events) == 0 || events[0].Type != EventTypeRegenerated {
		t.Fatalf("expected first frame to be %q, got %+v", EventTypeRegenerated, events)
	}
	payload, ok := events[0].Payload.(RegeneratedEvent)
	if !ok {
		t.Fatalf("expected RegeneratedEvent payload, got %T", events[0].Payload)
	}
	if payload.PreviousAssistantIndex != 2 {
		t.Errorf("expected PreviousAssistantIndex=2, got %d", payload.PreviousAssistantIndex)
	}
	if payload.TruncatedAt != 1 {
		t.Errorf("expected TruncatedAt=1 (only [system] survives the rewind), got %d", payload.TruncatedAt)
	}

	// History must now end with the new assistant answer.
	after, _ := sm.History(context.Background(), "s1")
	if last := after[len(after)-1]; last.Role != "assistant" || !strings.Contains(last.Content, "regenerated") {
		t.Fatalf("expected new assistant answer to be persisted, got %+v", last)
	}
}

func TestRegenerate_NoUserMessageReturnsSentinel(t *testing.T) {
	provider := &scriptProvider{}
	loop, _ := setup(provider)

	seq, err := loop.Regenerate(context.Background(), "empty")
	if !errors.Is(err, ErrNothingToRegenerate) {
		t.Fatalf("expected ErrNothingToRegenerate, got %v", err)
	}
	if seq != nil {
		t.Fatalf("expected nil iterator on sentinel return, got %v", seq)
	}
}

func TestContinue_ResumesFromInterruptedHistory(t *testing.T) {
	// Build a history snapshot that looks like a MaxIters-interrupted turn:
	// user is asking, the assistant produced one tool call + result, but no
	// final answer arrived. canContinue should accept it; the scripted
	// follow-up turn delivers the final content.
	provider := &scriptProvider{turns: []LLMResult{
		{Content: "finishing the thought"},
	}}
	loop, sm := setup(provider)
	ctx := context.Background()

	seed := []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "summarize"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "echo", Arguments: `"a"`}}},
		{Role: "tool", ToolCallID: "c1", Content: "echo:a"},
	}
	sm.SaveHistory(ctx, "s1", seed)

	seq, err := loop.Continue(ctx, "s1")
	if err != nil {
		t.Fatalf("Continue: %v", err)
	}
	events := drainSeq(seq)
	if len(events) == 0 || events[0].Type != EventTypeContinued {
		t.Fatalf("expected first frame %q, got %+v", EventTypeContinued, events)
	}
	payload, ok := events[0].Payload.(ContinuedEvent)
	if !ok {
		t.Fatalf("expected ContinuedEvent payload, got %T", events[0].Payload)
	}
	if payload.ContinuedFromIndex != 3 {
		t.Errorf("expected ContinuedFromIndex=3 (index of trailing tool result), got %d", payload.ContinuedFromIndex)
	}

	after, _ := sm.History(ctx, "s1")
	last := after[len(after)-1]
	if last.Role != "assistant" || !strings.Contains(last.Content, "finishing") {
		t.Fatalf("expected final assistant answer appended, got %+v", last)
	}
}

func TestContinue_CleanFinalReturnsSentinel(t *testing.T) {
	provider := &scriptProvider{}
	loop, sm := setup(provider)
	ctx := context.Background()

	// Clean final-assistant ending — no dangling tool_calls, no tool tail.
	sm.SaveHistory(ctx, "s1", []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "all done"},
	})

	seq, err := loop.Continue(ctx, "s1")
	if !errors.Is(err, ErrNothingToContinue) {
		t.Fatalf("expected ErrNothingToContinue, got %v", err)
	}
	if seq != nil {
		t.Fatalf("expected nil iterator on sentinel return, got %v", seq)
	}
}

func TestCanContinue_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		msgs []history.Message
		want bool
	}{
		{"empty", nil, false},
		{"system-only", []history.Message{{Role: "system"}}, false},
		{"clean-final-assistant", []history.Message{{Role: "assistant", Content: "done"}}, false},
		{"dangling-tool-call", []history.Message{{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1"}}}}, true},
		{"trailing-user", []history.Message{{Role: "system"}, {Role: "user", Content: "hi"}}, true},
		{"trailing-tool-result", []history.Message{{Role: "tool", ToolCallID: "c1", Content: "ok"}}, true},
	}
	for _, tc := range cases {
		if got := canContinue(tc.msgs); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRegenerate_TruncationIsToolPairSafe(t *testing.T) {
	// Seed a history whose last user is followed by a dangling tool-call group
	// (assistant tool_use without matching tool_result). After Regenerate
	// rewinds to before that user, the prior context still contains a
	// tool_use/tool_result pair that must survive intact.
	provider := &scriptProvider{turns: []LLMResult{
		{Content: "ok"},
	}}
	loop, sm := setup(provider)
	ctx := context.Background()

	sm.SaveHistory(ctx, "s1", []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "older"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "echo"}}},
		{Role: "tool", ToolCallID: "c1", Content: "echo:older"},
		{Role: "assistant", Content: "older answer"},
		{Role: "user", Content: "newer"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c2", Name: "echo"}}},
		// c2's tool result is missing — simulates a crash mid-wave.
	})

	seq, err := loop.Regenerate(ctx, "s1")
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	_ = drainSeq(seq)

	// After the rewind + replay the persisted history must keep the older
	// completed tool group [assistant tool_use, tool, assistant final] intact
	// and never contain a dangling tool_use without its tool_result.
	after, _ := sm.History(ctx, "s1")
	for i, m := range after {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			// Verify every tool_call has a matching tool result later in history.
			for _, tc := range m.ToolCalls {
				matched := false
				for j := i + 1; j < len(after); j++ {
					if after[j].Role == "tool" && after[j].ToolCallID == tc.ID {
						matched = true
						break
					}
					if after[j].Role == "user" || after[j].Role == "assistant" && len(after[j].ToolCalls) > 0 {
						break
					}
				}
				if !matched {
					t.Fatalf("dangling tool_call %q survived Regenerate: %+v", tc.ID, after)
				}
			}
		}
	}
}

func TestRegenerate_RefusedByHookKeepsTheAnswer(t *testing.T) {
	ctx := context.Background()
	loop, sm := setup(&scriptProvider{turns: []LLMResult{{Content: "first"}}})
	if _, err := loop.RunIteration(ctx, "s1", "q"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	loop.BeforeHooks = []Hook{func(context.Context, string, string) error { return errors.New("slow down") }}

	seq, err := loop.Regenerate(ctx, "s1")
	if err != nil {
		t.Fatalf("Regenerate: %v", err)
	}
	if _, err := drain(seq); !errors.Is(err, ErrHookRejected) {
		t.Fatalf("err = %v, want ErrHookRejected", err)
	}
	if got, _ := sm.History(ctx, "s1"); len(got) != 3 || got[2].Content != "first" {
		t.Fatalf("history = %+v, want it untouched", got)
	}
}

func TestRegenerate_UnansweredTurnSupersedesNothing(t *testing.T) {
	ctx := context.Background()
	loop, sm := setup(&scriptProvider{turns: []LLMResult{{Content: "new"}, {Content: "new"}}})
	for key, seed := range map[string][]history.Message{
		"later": {{Role: "system", Content: "sys"}, {Role: "user", Content: "a"}, {Role: "assistant", Content: "b"}, {Role: "user", Content: "c"}},
		"first": {{Role: "system", Content: "sys"}, {Role: "user", Content: "a"}},
	} {
		if err := sm.SaveHistory(ctx, key, seed); err != nil {
			t.Fatal(err)
		}
		seq, err := loop.Regenerate(ctx, key)
		if err != nil {
			t.Fatalf("Regenerate: %v", err)
		}
		for i, ev := range drainSeq(seq) {
			switch p := ev.Payload.(type) {
			case RegeneratedEvent:
				if i != 0 || p.PreviousAssistantIndex != -1 {
					t.Errorf("%s: frame %d = %+v, want the first frame with index -1", key, i, p)
				}
			case SessionCreatedEvent:
				t.Errorf("%s: announced an existing session as new", key)
			}
		}
	}
}

// Continue and Resume are runs too: the policy gate and the memory notes
// apply to them as they do to Run.
func TestContinueAndResume_RunHooksAndLoadMemory(t *testing.T) {
	ctx := context.Background()
	store := memory.NewInMemStore()
	if err := store.Put(ctx, "u", memory.Note{Key: "k", Content: "likes tea"}); err != nil {
		t.Fatal(err)
	}
	seed := []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "wipe it"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "wipe", Arguments: `{}`}}},
	}
	for name, start := range map[string]func(*AgentLoop) (iter.Seq[StreamEvent], error){
		"continue": func(al *AgentLoop) (iter.Seq[StreamEvent], error) { return al.Continue(ctx, "s1") },
		"resume": func(al *AgentLoop) (iter.Seq[StreamEvent], error) {
			return al.Resume(ctx, "s1", map[string]bool{"c1": true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			provider := &capturingProvider{}
			wipe := &sideEffectTool{name: "wipe", confirm: true}
			loop, sm := setup(provider, wipe)
			loop.Memory = store
			loop.MemoryScopeFn = func(context.Context, string) string { return "u" }
			if err := sm.SaveHistory(ctx, "s1", seed); err != nil {
				t.Fatal(err)
			}

			var input string
			loop.BeforeHooks = []Hook{func(_ context.Context, _, in string) error { input = in; return errors.New("no") }}
			seq, err := start(loop)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := drain(seq); !errors.Is(err, ErrHookRejected) {
				t.Fatalf("err = %v, want ErrHookRejected", err)
			}
			if got, _ := sm.History(ctx, "s1"); input != "wipe it" || len(got) != len(seed) || wipe.runs.Load() != 0 {
				t.Fatalf("hook input %q, history %d messages, %d runs; want the user's text and nothing changed", input, len(got), wipe.runs.Load())
			}

			loop.BeforeHooks = nil
			if seq, err = start(loop); err != nil {
				t.Fatal(err)
			}
			if _, err := drain(seq); err != nil {
				t.Fatalf("run: %v", err)
			}
			if sys := provider.seenMsgs[0][0].Content; !strings.Contains(sys, "likes tea") {
				t.Fatalf("system prompt %q lacks the memory notes", sys)
			}
		})
	}
}

// saveSpy records the role of the last message of each save.
type saveSpy struct {
	SessionManager
	tails []string
}

func (s *saveSpy) SaveHistory(ctx context.Context, key string, msgs []history.Message) error {
	s.tails = append(s.tails, msgs[len(msgs)-1].Role)
	return s.SessionManager.SaveHistory(ctx, key, msgs)
}

func TestRegenerate_NeverStoresHistoryWithoutTheQuestion(t *testing.T) {
	ctx := context.Background()
	loop, sm := setup(&scriptProvider{turns: []LLMResult{{Content: "a1"}, {Content: "a2"}}})
	if _, err := loop.RunIteration(ctx, "s1", "q"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	regenerate := func() error {
		seq, err := loop.Regenerate(ctx, "s1")
		if err != nil {
			t.Fatalf("Regenerate: %v", err)
		}
		_, err = drain(seq)
		return err
	}

	loop.Sessions = &failingSaves{InMemSessionManager: sm}
	if err := regenerate(); !errors.Is(err, ErrSaveHistory) {
		t.Fatalf("err = %v, want ErrSaveHistory", err)
	}
	if got, _ := sm.History(ctx, "s1"); len(got) != 3 || got[2].Content != "a1" {
		t.Fatalf("history = %+v, want it untouched", got)
	}

	spy := &saveSpy{SessionManager: sm}
	loop.Sessions = spy
	if err := regenerate(); err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if len(spy.tails) != 2 || spy.tails[0] != "user" || spy.tails[1] != "assistant" {
		t.Fatalf("saves ended with %v, want [user assistant]", spy.tails)
	}
}
