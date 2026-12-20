package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// ctxValueCapturingProvider records ctx.Value(testCtxKey{}) on each LLM call
// so tests can assert that values stamped on the parent ctx survive into
// the async worker.
type ctxValueCapturingProvider struct {
	mu     sync.Mutex
	seen   []any
	called chan struct{}
}

type testCtxKey struct{}

func (p *ctxValueCapturingProvider) GenerateStream(ctx context.Context, _ []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	p.mu.Lock()
	p.seen = append(p.seen, ctx.Value(testCtxKey{}))
	p.mu.Unlock()
	if p.called != nil {
		select {
		case p.called <- struct{}{}:
		default:
		}
	}
	ch <- Event(ContentEvent{Text: "done"})
	return LLMResult{Content: "done"}, nil
}

// TestAsyncTaskManager_PropagatesParentCtxValues locks in the contract that
// values stamped on parentCtx (user_id, request_id, tracer spans, etc.)
// flow into the worker. The pre-fix implementation passed
// context.Background() to the worker, dropping every value the caller
// installed and breaking middleware-driven systems.
func TestAsyncTaskManager_PropagatesParentCtxValues(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	prov := &ctxValueCapturingProvider{called: make(chan struct{}, 1)}
	mgr := NewAsyncTaskManager(sm, reg, prov)

	parentCtx := context.WithValue(context.Background(), testCtxKey{}, "tenant-42")
	if _, err := mgr.StartTask(parentCtx, "parent", "worker", "do something"); err != nil {
		t.Fatalf("StartTask: %v", err)
	}

	select {
	case <-prov.called:
	case <-time.After(2 * time.Second):
		t.Fatal("worker provider was never invoked")
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.seen) == 0 {
		t.Fatal("provider recorded no ctx-value samples")
	}
	got := prov.seen[0]
	if got != "tenant-42" {
		t.Fatalf("worker ctx lost parent value — got %v, want %q", got, "tenant-42")
	}
}

// TestAsyncTaskManager_ParentCancelDoesNotKillWorker locks in the second
// half of the contract: the worker is detached from parentCtx's Done
// channel so that an SSE request closing (or any caller cancellation)
// does not abort an in-flight long-running tool (Veo poll, image
// generation, etc.).
func TestAsyncTaskManager_ParentCancelDoesNotKillWorker(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	reg := tools.NewRegistry()
	prov := &ctxValueCapturingProvider{called: make(chan struct{}, 1)}
	mgr := NewAsyncTaskManager(sm, reg, prov)

	parentCtx, cancel := context.WithCancel(context.Background())
	if _, err := mgr.StartTask(parentCtx, "parent", "worker", "do something"); err != nil {
		t.Fatalf("StartTask: %v", err)
	}

	cancel() // kill the parent ctx immediately

	select {
	case <-prov.called:
		// Worker still ran to completion despite the parent cancel — the
		// async-detachment invariant holds.
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not run after parent cancellation — async-detachment invariant broken")
	}
}

// msgCapturingProvider records the last message of each request.
type msgCapturingProvider struct {
	last   chan string
	answer string
}

func (p *msgCapturingProvider) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, ch chan<- StreamEvent) (LLMResult, error) {
	select {
	case p.last <- msgs[len(msgs)-1].Content:
	default:
	}
	ch <- Event(ContentEvent{Text: p.answer})
	return LLMResult{Content: p.answer}, nil
}

// The worker applies the caller's DynamicContext, called with the caller's
// session key rather than the worker's own.
func TestAsyncTaskManager_WorkerAppliesDynamicContext(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	prov := &msgCapturingProvider{last: make(chan string, 1), answer: "done"}
	mgr := NewAsyncTaskManager(sm, tools.NewRegistry(), prov)

	dc := func(_ context.Context, key string) string { return "user of " + key }
	parentCtx := WithDynamicContextFunc(context.Background(), bindSessionKey(dc, "parent"))
	if _, err := mgr.StartTask(parentCtx, "parent", "worker", "do something"); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	select {
	case got := <-prov.last:
		if want := dynamicContextSentinel + "\nuser of parent"; got != want {
			t.Fatalf("last message = %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker provider was never invoked")
	}
}

func TestBindSessionKey(t *testing.T) {
	if bindSessionKey(nil, "k") != nil {
		t.Fatal("nil func must stay nil")
	}
	fn := bindSessionKey(func(_ context.Context, key string) string { return key }, "user")
	// A nested worker rebinds the inherited func; the user's key must win.
	nested := bindSessionKey(fn, "subagent-x-1")
	if got := nested(context.Background(), "async-y-2"); got != "user" {
		t.Fatalf("got %q, want the user's key", got)
	}
}
