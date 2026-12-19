package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWithConfirmHITL_RoundTrip(t *testing.T) {
	called := false
	fn := func(_ context.Context, _, _ string) bool {
		called = true
		return true
	}
	ctx := WithConfirmHITL(context.Background(), fn)
	got := ConfirmHITLFromContext(ctx)
	if got == nil {
		t.Fatal("expected ConfirmFunc to be recoverable from ctx, got nil")
	}
	if !got(context.Background(), "any", "{}") || !called {
		t.Fatal("recovered ConfirmFunc did not delegate to the original")
	}
}

func TestWithConfirmHITL_NilIsZeroCost(t *testing.T) {
	// nil fn must return the same ctx; downstream FromContext stays nil.
	parent := context.Background()
	ctx := WithConfirmHITL(parent, nil)
	if ctx != parent {
		t.Fatal("WithConfirmHITL(nil) should not wrap the ctx")
	}
	if ConfirmHITLFromContext(ctx) != nil {
		t.Fatal("expected no ConfirmFunc on a ctx that was never stamped")
	}
}

func TestConfirmHITLFromContext_AbsentReturnsNil(t *testing.T) {
	if ConfirmHITLFromContext(context.Background()) != nil {
		t.Fatal("background ctx should carry no ConfirmFunc")
	}
}

func TestWithConfirmHITLTimeout_RoundTrip(t *testing.T) {
	want := 2 * time.Minute
	ctx := WithConfirmHITLTimeout(context.Background(), want)
	if got := ConfirmHITLTimeoutFromContext(ctx); got != want {
		t.Fatalf("recovered timeout = %s, want %s", got, want)
	}
}

func TestWithConfirmHITLTimeout_ZeroIsZeroCost(t *testing.T) {
	parent := context.Background()
	if ctx := WithConfirmHITLTimeout(parent, 0); ctx != parent {
		t.Fatal("WithConfirmHITLTimeout(0) should not wrap the ctx")
	}
	if ctx := WithConfirmHITLTimeout(parent, -5*time.Second); ctx != parent {
		t.Fatal("WithConfirmHITLTimeout(negative) should not wrap the ctx")
	}
	if got := ConfirmHITLTimeoutFromContext(parent); got != 0 {
		t.Fatalf("expected zero timeout on a never-stamped ctx, got %s", got)
	}
}

func TestHITLGate_DoesNotWaitForACallbackThatIgnoresCtx(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	blocked := func(context.Context, string, string) bool { <-release; return true }
	newLoop := func() (*AgentLoop, *sideEffectTool) {
		tool := &sideEffectTool{name: "wipe", confirm: true}
		loop, _ := setup(&scriptProvider{turns: []LLMResult{
			{ToolCalls: []PendingToolCall{{ID: "c1", Name: "wipe", ArgsJSON: `{}`}}},
			{Content: "ok"},
		}}, tool)
		loop.ConfirmHITL = blocked
		return loop, tool
	}

	t.Run("timeout", func(t *testing.T) {
		loop, tool := newLoop()
		loop.ConfirmHITLTimeout = 5 * time.Millisecond
		timedOut := false
		for ev := range loop.RunText(context.Background(), "s1", "wipe") {
			if _, ok := ev.Payload.(HITLTimedOutEvent); ok {
				timedOut = true
			}
		}
		if !timedOut || tool.runs.Load() != 0 {
			t.Fatalf("timedOut=%v runs=%d, want a timeout and no execution", timedOut, tool.runs.Load())
		}
	})
	t.Run("cancel", func(t *testing.T) {
		loop, tool := newLoop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		if _, err := loop.RunIteration(ctx, "s1", "wipe"); !errors.Is(err, ErrContextCancelled) {
			t.Fatalf("err = %v, want ErrContextCancelled", err)
		}
		if tool.runs.Load() != 0 {
			t.Fatal("an unanswered call ran")
		}
	})
}
