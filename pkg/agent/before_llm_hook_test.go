package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// refuseAfter allows n calls, then refuses. It counts how often it is asked.
func refuseAfter(n int, asked *int) BeforeLLMHook {
	return func(context.Context, string, int) error {
		*asked++
		if *asked > n {
			return errors.New("spent")
		}
		return nil
	}
}

func TestBeforeLLMHook_RefusalAtRunStartStoresNothing(t *testing.T) {
	ctx := context.Background()
	loop, sm := setup(&scriptProvider{turns: []LLMResult{{Content: "first"}}})
	if _, err := loop.RunIteration(ctx, "s1", "q"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	asked := 0
	loop.BeforeLLMHooks = []BeforeLLMHook{refuseAfter(0, &asked)}
	loop.Retry = &RetryConfig{MaxRetries: 3, BaseDelay: time.Millisecond}

	_, err := loop.RunIteration(ctx, "s1", "again")
	if !errors.Is(err, ErrHookRejected) || errors.Is(err, ErrLLMFailure) {
		t.Fatalf("err = %v, want a hook rejection, not an LLM failure", err)
	}
	seq, rerr := loop.Regenerate(ctx, "s1")
	if rerr != nil {
		t.Fatalf("Regenerate: %v", rerr)
	}
	if _, err := drain(seq); !errors.Is(err, ErrHookRejected) {
		t.Fatalf("regenerate err = %v, want ErrHookRejected", err)
	}
	if asked != 2 {
		t.Fatalf("hook asked %d times for two refused runs, want 2", asked)
	}
	if got, _ := sm.History(ctx, "s1"); len(got) != 3 || got[2].Content != "first" {
		t.Fatalf("history = %+v, want it untouched", got)
	}
}

func TestBeforeLLMHook_AsksOncePerCallAndNeverRetriesARefusal(t *testing.T) {
	provider := &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{{ID: "c1", Name: "echo", ArgsJSON: `{}`}}},
		{Content: "unreachable"},
	}}
	loop, _ := setup(provider, &echoTool{name: "echo"})
	asked := 0
	loop.BeforeLLMHooks = []BeforeLLMHook{refuseAfter(1, &asked)}
	loop.Retry = &RetryConfig{MaxRetries: 3, BaseDelay: time.Millisecond}

	_, err := loop.RunIteration(context.Background(), "s1", "go")
	if !errors.Is(err, ErrHookRejected) || errors.Is(err, ErrLLMFailure) {
		t.Fatalf("err = %v, want a hook rejection, not an LLM failure", err)
	}
	if asked != 2 || provider.idx != 1 {
		t.Fatalf("hook asked %d times over %d calls, want 2 and 1", asked, provider.idx)
	}
}

// thinkingProvider records the thinking budget each call carried.
type thinkingProvider struct {
	reflectProvider
	budgets []int
}

func (p *thinkingProvider) GenerateStream(ctx context.Context, msgs []history.Message, reg *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.budgets = append(p.budgets, ThinkingBudgetFromContext(ctx))
	return p.reflectProvider.GenerateStream(ctx, msgs, reg, ch)
}

func TestReflect_RoundsPassTheHooksAndKeepThinking(t *testing.T) {
	provider := &thinkingProvider{reflectProvider: reflectProvider{turns: []string{"draft", "better", "best"}}}
	loop, _ := setup(provider)
	loop.Reflect = 3
	loop.ThinkingBudget = 4096
	asked := 0
	loop.BeforeLLMHooks = []BeforeLLMHook{refuseAfter(2, &asked)}

	got, err := loop.RunIteration(context.Background(), "s1", "q")
	if err != nil || got != "better" {
		t.Fatalf("answer = %q, %v; want the last allowed round's", got, err)
	}
	if asked != 3 || len(provider.budgets) != 2 || provider.budgets[1] != 4096 {
		t.Fatalf("asked=%d budgets=%v, want 3 checks and 2 calls with the same thinking budget", asked, provider.budgets)
	}
}
