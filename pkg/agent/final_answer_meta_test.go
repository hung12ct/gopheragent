package agent

import (
	"context"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// metaProvider answers each call with the next turn's text and meta, and
// records the meta of the last assistant message it was sent.
type metaProvider struct {
	turns []LLMResult
	seen  []string
}

func (p *metaProvider) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	seen := ""
	for _, m := range msgs {
		if m.Role == "assistant" {
			seen = string(m.ProviderMeta)
		}
	}
	p.seen = append(p.seen, seen)
	res := p.turns[0]
	p.turns = p.turns[1:]
	ch <- Event(ContentEvent{Text: res.Content})
	return res, nil
}

// Some providers refuse a later request that lacks the state of an earlier
// final answer, so it is stored like that of a tool turn.
func TestFinalAnswerKeepsProviderMeta(t *testing.T) {
	p := &metaProvider{turns: []LLMResult{
		{Content: "one", ProviderMeta: []byte("m1")},
		{Content: "two"},
	}}
	loop := NewAgentLoop(history.NewInMemSessionManager("sys"), tools.NewRegistry(), p)
	for _, q := range []string{"a", "b"} {
		if _, err := loop.RunIteration(context.Background(), "s", q); err != nil {
			t.Fatalf("RunIteration: %v", err)
		}
	}
	if p.seen[1] != "m1" {
		t.Fatalf("second run was sent meta %q, want m1", p.seen[1])
	}
}

// The stored meta is the one that came with the stored text.
func TestReflectMetaFollowsKeptAnswer(t *testing.T) {
	turns := func() []LLMResult {
		return []LLMResult{
			{Content: "draft", ProviderMeta: []byte("m1")},
			{Content: "better", ProviderMeta: []byte("m2")},
		}
	}
	for name, tc := range map[string]struct {
		scorer Scorer
		want   string
	}{
		"adopted":  {nil, "m2"},
		"rejected": {ScorerFunc(func(_ context.Context, r RunResult) (float64, error) { return -float64(r.Round), nil }), "m1"},
	} {
		t.Run(name, func(t *testing.T) {
			p := &metaProvider{turns: turns()}
			sm := history.NewInMemSessionManager("sys")
			loop := NewAgentLoop(sm, tools.NewRegistry(), p)
			loop.Reflect, loop.Scorer = 1, tc.scorer
			if _, err := loop.RunIteration(context.Background(), "s", "q"); err != nil {
				t.Fatalf("RunIteration: %v", err)
			}
			msgs, err := sm.History(context.Background(), "s")
			if err != nil {
				t.Fatalf("History: %v", err)
			}
			if got := string(msgs[len(msgs)-1].ProviderMeta); got != tc.want {
				t.Fatalf("stored meta = %q, want %q", got, tc.want)
			}
			if p.seen[1] != "m1" {
				t.Fatalf("critique was sent meta %q, want m1", p.seen[1])
			}
		})
	}
}
