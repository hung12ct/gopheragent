package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

type stubTool struct{ name string }

func (s *stubTool) Descriptor() ToolDescriptor {
	return ToolDescriptor{
		Name:        s.name,
		Description: "stub",
		Display:     DefaultDisplay(s.name, "stub"),
	}
}

func (s *stubTool) Execute(_ context.Context, _ string) (Result, error) { return Result{}, nil }

func TestRegistry_RegisterAndGet(t *testing.T) {
	r := NewRegistry()
	r.Register(&stubTool{name: "alpha"})

	tool, ok := r.Get("alpha")
	if !ok || tool.Descriptor().Name != "alpha" {
		t.Fatal("expected to find registered tool")
	}

	_, ok = r.Get("nonexistent")
	if ok {
		t.Fatal("expected false for missing tool")
	}
}

func TestRegistry_All_DeterministicOrder(t *testing.T) {
	r := NewRegistry()
	r.Register(&stubTool{name: "charlie"})
	r.Register(&stubTool{name: "alpha"})
	r.Register(&stubTool{name: "bravo"})

	all := r.All()
	if len(all) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(all))
	}
	expected := []string{"alpha", "bravo", "charlie"}
	for i, tool := range all {
		if tool.Descriptor().Name != expected[i] {
			t.Fatalf("expected %q at index %d, got %q", expected[i], i, tool.Descriptor().Name)
		}
	}
}

func TestRegistry_RejectsDuplicateKeepsFirst(t *testing.T) {
	r := NewRegistry()
	first := &stubTool{name: "tool"}
	if err := r.Register(first); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	err := r.Register(&stubTool{name: "tool"})
	if !errors.Is(err, ErrDuplicateTool) {
		t.Fatalf("expected ErrDuplicateTool, got %v", err)
	}
	if r.Len() != 1 {
		t.Fatalf("expected 1 tool, got %d", r.Len())
	}
	got, _ := r.Get("tool")
	if got != Tool(first) {
		t.Fatalf("first registration must win")
	}
}

func TestRegistry_RejectsEmptyName(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(&stubTool{name: ""}); err == nil {
		t.Fatalf("expected an error for an empty name")
	}
	if r.Len() != 0 {
		t.Fatalf("expected empty registry, got %d", r.Len())
	}
}

func TestReportProgress_NoOpWithoutInjection(t *testing.T) {
	// Safe to call on a plain context — must not panic, must not block.
	ReportProgress(context.Background(), "ignored")
}

func TestReportProgress_InvokesInjectedFunc(t *testing.T) {
	var got []string
	ctx := WithProgressFunc(context.Background(), func(msg string) {
		got = append(got, msg)
	})
	ReportProgress(ctx, "one")
	ReportProgress(ctx, "two")

	if len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("expected [one two], got %v", got)
	}
}

func TestReportProgress_NilFuncIsNoOp(t *testing.T) {
	// Passing a nil func should not panic when ReportProgress is later called.
	ctx := WithProgressFunc(context.Background(), nil)
	ReportProgress(ctx, "still safe")
}

func TestWithProgressFunc_Chaining(t *testing.T) {
	// Inner injection overrides outer — standard context.WithValue semantics.
	var outer, inner int
	ctx := WithProgressFunc(context.Background(), func(string) { outer++ })
	ctx = WithProgressFunc(ctx, func(string) { inner++ })
	ReportProgress(ctx, "m")
	if inner != 1 || outer != 0 {
		t.Fatalf("expected inner=1 outer=0, got inner=%d outer=%d", inner, outer)
	}
}

type raceProbeTool struct{ name string }

func (n raceProbeTool) Descriptor() ToolDescriptor { return ToolDescriptor{Name: n.name} }
func (n raceProbeTool) Execute(context.Context, string) (Result, error) {
	return Text("ok"), nil
}

// Debug mode used to build its wrappers lazily inside Get/All, which hold
// only a read lock — a shared lock, so concurrent lookups raced on the map
// and could trip a concurrent map write. The loop dispatches tools in
// parallel, and debug mode is what you turn on to investigate that.
func TestRegistry_DebugModeConcurrentAccessIsRaceFree(t *testing.T) {
	reg := NewRegistry()
	reg.EnableDebug(slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, n := range []string{"a", "b", "c", "d"} {
		reg.Register(raceProbeTool{name: n})
	}

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, ok := reg.Get("a"); !ok {
				t.Errorf("Get(a) failed")
			}
			if got := len(reg.All()); got != 4 {
				t.Errorf("All() returned %d tools", got)
			}
			// Registering concurrently exercises the write path too.
			if i%10 == 0 {
				if err := reg.Register(raceProbeTool{name: "a"}); !errors.Is(err, ErrDuplicateTool) {
					t.Errorf("re-register: expected ErrDuplicateTool, got %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
}

// Wrapping must survive both orderings: tools registered before debug is
// enabled, and after.
func TestRegistry_DebugWrapsRegardlessOfOrder(t *testing.T) {
	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	reg := NewRegistry()
	reg.Register(raceProbeTool{name: "before"})
	reg.EnableDebug(logger)
	reg.Register(raceProbeTool{name: "after"})

	for _, name := range []string{"before", "after"} {
		tool, ok := reg.Get(name)
		if !ok {
			t.Fatalf("%s missing", name)
		}
		if _, err := tool.Execute(context.Background(), "{}"); err != nil {
			t.Fatalf("execute %s: %v", name, err)
		}
		if !strings.Contains(buf.String(), name) {
			t.Fatalf("debug wrapper did not log for %q registered %s enabling debug: %q", name, name, buf.String())
		}
		buf.Reset()
	}

	// A clone must keep its wrappers rather than silently losing them.
	clone := reg.Clone()
	tool, _ := clone.Get("before")
	if _, err := tool.Execute(context.Background(), "{}"); err != nil {
		t.Fatalf("clone execute: %v", err)
	}
	if !strings.Contains(buf.String(), "before") {
		t.Fatalf("clone lost debug wrapping: %q", buf.String())
	}
}

func TestResult_StringRendersModelFacingText(t *testing.T) {
	// String() is what keeps `go vet` happy about %s/%q on a Result in
	// adopter code — the *Degradation field makes the bare struct
	// unprintable. If this method is ever removed, every downstream
	// caller that logs a Result starts failing vet.
	var _ fmt.Stringer = Result{}

	res := Result{
		Text:       "report written",
		Structured: map[string]int{"rows": 3},
		Degraded:   &Degradation{Reason: "index update failed"},
	}
	// Delimiters keep this a genuine %s-verb exercise rather than a bare
	// Sprintf-of-a-Stringer, which staticcheck rightly rewrites away.
	if got := fmt.Sprintf("[%s]", res); got != "[report written]" {
		t.Fatalf("%%s rendered %q, want the model-facing text", got)
	}
	if got := fmt.Sprintf("%q", res); got != `"report written"` {
		t.Fatalf("%%q rendered %s, want a quoted text", got)
	}
	// %v routes through String too, so a debug line stays readable
	// instead of printing a raw pointer.
	if got := fmt.Sprintf("%v", res); got != "report written" {
		t.Fatalf("%%v rendered %q, want the model-facing text", got)
	}
	if got := Text("plain").String(); got != "plain" {
		t.Fatalf("Text().String() = %q", got)
	}
}
