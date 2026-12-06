package tools

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// mockTool is a simple Tool for testing middleware.
type mockTool struct {
	name    string
	execFn  func(ctx context.Context, args string) (string, error)
	latency time.Duration
}

func (m *mockTool) Descriptor() ToolDescriptor {
	return ToolDescriptor{
		Name:        m.name,
		Description: "mock",
		Display:     DefaultDisplay(m.name, "mock"),
	}
}

func (m *mockTool) Execute(ctx context.Context, args string) (Result, error) {
	if m.latency > 0 {
		select {
		case <-time.After(m.latency):
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	if m.execFn != nil {
		s, err := m.execFn(ctx, args)
		if err != nil {
			return Result{}, err
		}
		return Text(s), nil
	}
	return Text("ok:" + args), nil
}

func TestWithTiming_CallbackFired(t *testing.T) {
	var gotName string
	var gotDuration time.Duration
	var gotErr error
	called := false

	tool := Chain(&mockTool{name: "mytool"}, WithTiming(func(name string, d time.Duration, err error) {
		called = true
		gotName = name
		gotDuration = d
		gotErr = err
	}))

	result, err := tool.Execute(context.Background(), "arg")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Text != "ok:arg" {
		t.Fatalf("unexpected result: %q", result.Text)
	}
	if !called {
		t.Fatal("timing callback not called")
	}
	if gotName != "mytool" {
		t.Fatalf("expected name 'mytool', got %q", gotName)
	}
	if gotDuration < 0 {
		t.Fatal("duration should be non-negative")
	}
	if gotErr != nil {
		t.Fatalf("expected nil error in callback, got: %v", gotErr)
	}
}

func TestWithTiming_ErrorPropagated(t *testing.T) {
	boom := errors.New("tool failed")
	var callbackErr error

	tool := Chain(
		&mockTool{name: "t", execFn: func(_ context.Context, _ string) (string, error) { return "", boom }},
		WithTiming(func(_ string, _ time.Duration, err error) { callbackErr = err }),
	)

	_, err := tool.Execute(context.Background(), "{}")
	if !errors.Is(err, boom) {
		t.Fatalf("expected original error, got: %v", err)
	}
	if !errors.Is(callbackErr, boom) {
		t.Fatalf("expected callback to receive same error, got: %v", callbackErr)
	}
}

func TestWithTimeout_KillsSlowTool(t *testing.T) {
	slow := &mockTool{name: "slow", latency: 200 * time.Millisecond}
	tool := Chain(slow, WithTimeout(20*time.Millisecond))

	_, err := tool.Execute(context.Background(), "{}")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got: %v", err)
	}
}

func TestWithTimeout_FastToolSucceeds(t *testing.T) {
	fast := &mockTool{name: "fast"}
	tool := Chain(fast, WithTimeout(500*time.Millisecond))

	result, err := tool.Execute(context.Background(), "hello")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Text != "ok:hello" {
		t.Fatalf("unexpected result: %q", result.Text)
	}
}

func TestWithRateLimit_ThrottlesExcessCalls(t *testing.T) {
	var execCount int32
	tool := Chain(
		&mockTool{name: "rl", execFn: func(_ context.Context, _ string) (string, error) {
			atomic.AddInt32(&execCount, 1)
			return "ok", nil
		}},
		WithRateLimit(10), // 10 rps → 100ms between calls
	)

	start := time.Now()
	for i := 0; i < 3; i++ {
		_, err := tool.Execute(context.Background(), "{}")
		if err != nil {
			t.Fatalf("unexpected error on call %d: %v", i, err)
		}
	}
	elapsed := time.Since(start)

	// 3 calls at 10 rps = at least 200ms between first and last
	if elapsed < 150*time.Millisecond {
		t.Fatalf("rate limit not enforced: 3 calls finished in %s (expected ≥150ms)", elapsed)
	}
	if atomic.LoadInt32(&execCount) != 3 {
		t.Fatalf("expected 3 executions, got %d", execCount)
	}
}

// TestWithRateLimit_ConcurrentBurstIsSpaced pins slot reservation: N calls
// arriving together must be spread over (N-1) intervals, not fire at once.
func TestWithRateLimit_ConcurrentBurstIsSpaced(t *testing.T) {
	tool := Chain(&mockTool{name: "rl"}, WithRateLimit(20)) // 50ms between calls
	const n = 5
	var wg sync.WaitGroup
	start := time.Now()
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tool.Execute(context.Background(), "{}"); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 190*time.Millisecond {
		t.Fatalf("burst of %d calls at 20 rps finished in %s (want >= 200ms)", n, elapsed)
	}
}

func TestWithRateLimit_CancelDuringWait(t *testing.T) {
	tool := Chain(&mockTool{name: "rl"}, WithRateLimit(1)) // 1 rps → 1s wait
	// First call to set lastCall
	tool.Execute(context.Background(), "{}") //nolint
	// Second call with immediately-cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := tool.Execute(ctx, "{}")
	if err == nil {
		t.Fatal("expected error when context cancelled during rate limit wait")
	}
}

// Calls cancelled while waiting hold no slot, so they never delay the
// calls after them (a cancelled parallel wave must not stall the next run).
func TestWithRateLimit_CancelledBurstDoesNotDelayLaterCalls(t *testing.T) {
	tool := Chain(&mockTool{name: "rl"}, WithRateLimit(20)) // 50ms between calls
	tool.Execute(context.Background(), "{}")                //nolint // takes the first slot
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tool.Execute(ctx, "{}"); err == nil {
				t.Error("want the wait cancelled")
			}
		}()
	}
	wg.Wait()
	start := time.Now()
	if _, err := tool.Execute(context.Background(), "{}"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if waited := time.Since(start); waited > 100*time.Millisecond {
		t.Fatalf("call after a cancelled burst waited %s, want at most one interval", waited)
	}
}

func TestChain_OrderPreserved(t *testing.T) {
	var order []string
	makeMiddleware := func(name string) Middleware {
		return func(next Tool) Tool {
			return &wrappedTool{
				Tool: next,
				executeFn: func(ctx context.Context, args string) (Result, error) {
					order = append(order, name+":before")
					res, err := next.Execute(ctx, args)
					order = append(order, name+":after")
					return res, err
				},
			}
		}
	}

	tool := Chain(&mockTool{name: "base"}, makeMiddleware("A"), makeMiddleware("B"), makeMiddleware("C"))
	tool.Execute(context.Background(), "{}")

	want := []string{"A:before", "B:before", "C:before", "C:after", "B:after", "A:after"}
	if len(order) != len(want) {
		t.Fatalf("expected %v, got %v", want, order)
	}
	for i, w := range want {
		if order[i] != w {
			t.Fatalf("position %d: expected %q got %q (full: %v)", i, w, order[i], order)
		}
	}
}

func TestWithLogging_DoesNotPanic(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tool := Chain(&mockTool{name: "log_tool"}, WithLogging(logger))
	// Just verify no panic and passthrough works
	result, err := tool.Execute(context.Background(), "payload")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Text != "ok:payload" {
		t.Fatalf("unexpected result: %q", result.Text)
	}
}

// TestWithLogging_IncludesToolCallID pins the v0.19.0 contract: WithLogging
// auto-reads the per-Execute correlation ID off ctx and emits it on entry
// + exit log records, so adopters get reliable pairing without writing
// custom slog handlers.
func TestWithLogging_IncludesToolCallID(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tool := Chain(&mockTool{name: "log_tool"}, WithLogging(logger))

	ctx := WithToolCallID(context.Background(), "trace-xyz")
	if _, err := tool.Execute(ctx, "payload"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, `"tool_call_id":"trace-xyz"`) {
		t.Fatalf("expected tool_call_id in log output: %s", out)
	}
	// duration_ms should land on the exit lines so latency audits work.
	if !strings.Contains(out, `"duration_ms"`) {
		t.Fatalf("expected duration_ms on exit line: %s", out)
	}
}

// TestWithLogging_ContextExtractor pins the v0.19.0 LoggingOption: adopters
// surface ctx-scoped values (trace_id, user_id, …) without having to write
// a custom slog.Handler bridge.
func TestWithLogging_ContextExtractor(t *testing.T) {
	type traceKey struct{}
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tool := Chain(&mockTool{name: "log_tool"}, WithLogging(logger,
		WithContextExtractor(func(ctx context.Context) []slog.Attr {
			if v, ok := ctx.Value(traceKey{}).(string); ok {
				return []slog.Attr{slog.String("trace_id", v)}
			}
			return nil
		}),
	))

	ctx := context.WithValue(context.Background(), traceKey{}, "abc-123")
	if _, err := tool.Execute(ctx, "payload"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), `"trace_id":"abc-123"`) {
		t.Fatalf("extractor did not surface ctx value: %s", buf.String())
	}
}

// TestWithLogging_SuccessLevelDemotesEntryAndOk pins the noise-control knob:
// passing WithSuccessLevel(LevelDebug) sends entry + ok lines below a
// LevelInfo handler's threshold so they get filtered out, while errors
// (always LevelError) still surface.
func TestWithLogging_SuccessLevelDemotesEntryAndOk(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	tool := Chain(&mockTool{name: "log_tool"}, WithLogging(logger, WithSuccessLevel(slog.LevelDebug)))

	if _, err := tool.Execute(context.Background(), "payload"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(buf.String(), `"msg":"tool call"`) || strings.Contains(buf.String(), `"msg":"tool ok"`) {
		t.Fatalf("entry/ok lines should be below LevelInfo when demoted to Debug — got: %s", buf.String())
	}

	// Error path still surfaces at LevelError.
	buf.Reset()
	failTool := Chain(&mockTool{
		name:   "fail",
		execFn: func(_ context.Context, _ string) (string, error) { return "", errors.New("boom") },
	}, WithLogging(logger, WithSuccessLevel(slog.LevelDebug)))
	_, _ = failTool.Execute(context.Background(), "payload")
	if !strings.Contains(buf.String(), `"msg":"tool error"`) {
		t.Fatalf("error line must surface even with SuccessLevel=Debug: %s", buf.String())
	}
}

// TestWithLogging_ArgsTruncation pins the args-budget knob: oversized args
// are replaced with their prefix + a length marker so log lines stay
// bounded for tools that accept large blobs.
func TestWithLogging_ArgsTruncation(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tool := Chain(&mockTool{name: "log_tool"}, WithLogging(logger, WithArgsTruncation(8)))

	bigArgs := strings.Repeat("x", 200)
	if _, err := tool.Execute(context.Background(), bigArgs); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "truncated, 200 bytes total") {
		t.Fatalf("expected truncation marker with original length: %s", out)
	}
	if strings.Count(out, "x") > 50 { // 8 prefix bytes + JSON encoding noise; never the full 200
		t.Fatalf("truncation did not cap the args payload: %s", out)
	}
}

// TestTruncateArgs_KeepsRuneBoundary pins that the cut never splits a
// multi-byte UTF-8 character.
func TestTruncateArgs_KeepsRuneBoundary(t *testing.T) {
	args := strings.Repeat("é", 10) // 2 bytes each
	got := truncateArgs(args, 5)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated args are not valid UTF-8: %q", got)
	}
	if !strings.HasPrefix(got, "éé...") {
		t.Fatalf("want 2-rune prefix, got %q", got)
	}
}

func TestMiddleware_PassthroughMethods(t *testing.T) {
	base := &mockTool{name: "base"}
	wrapped := Chain(base, WithTimeout(time.Second))

	desc := wrapped.Descriptor()
	if desc.Name != "base" {
		t.Fatalf("Descriptor.Name should pass through, got %q", desc.Name)
	}
	if desc.Description != "mock" {
		t.Fatalf("Descriptor.Description should pass through")
	}
	if desc.RequiresConfirmation {
		t.Fatal("Descriptor.RequiresConfirmation should pass through")
	}
}

// ── Benchmarks ────────────────────────────────────────────────────────────────

func BenchmarkChain_NoMiddleware(b *testing.B) {
	tool := &mockTool{name: "bench"}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tool.Execute(ctx, "{}")
	}
}

func BenchmarkChain_WithTiming(b *testing.B) {
	tool := Chain(&mockTool{name: "bench"}, WithTiming(func(_ string, _ time.Duration, _ error) {}))
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tool.Execute(ctx, "{}")
	}
}

// schemaTool is a mockTool variant that returns a configurable schema and
// counts Descriptor() calls so tests can assert the schema is cached.
type schemaTool struct {
	mockTool
	schema      ToolSchema
	schemaCalls atomic.Int32
}

func (s *schemaTool) Descriptor() ToolDescriptor {
	s.schemaCalls.Add(1)
	return ToolDescriptor{
		Name:        s.name,
		Description: "mock",
		Parameters:  s.schema,
		Display:     DefaultDisplay(s.name, "mock"),
	}
}

func schemaObj(required []string, props map[string]any) ToolSchema {
	return ToolSchema{Type: "object", Properties: props, Required: required}
}

func TestWithSchemaValidation_Valid(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "search"},
		schema:   schemaObj([]string{"q"}, map[string]any{"q": map[string]any{"type": "string"}}),
	}
	tool := Chain(st, WithSchemaValidation())
	out, err := tool.Execute(context.Background(), `{"q":"hi"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Text != `ok:{"q":"hi"}` {
		t.Fatalf("unexpected output: %q", out.Text)
	}
}

func TestWithSchemaValidation_MissingRequired(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "search"},
		schema:   schemaObj([]string{"q"}, map[string]any{"q": map[string]any{"type": "string"}}),
	}
	tool := Chain(st, WithSchemaValidation())
	_, err := tool.Execute(context.Background(), `{}`)
	if err == nil || !containsStr(err.Error(), `missing required property "q"`) {
		t.Fatalf("expected missing-required error, got: %v", err)
	}
}

func TestWithSchemaValidation_NonObject(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "search"},
		schema:   schemaObj(nil, nil),
	}
	tool := Chain(st, WithSchemaValidation())
	_, err := tool.Execute(context.Background(), `"just a string"`)
	if err == nil || !containsStr(err.Error(), "expected JSON object") {
		t.Fatalf("expected non-object error, got: %v", err)
	}
}

func TestWithSchemaValidation_MalformedJSON(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "search"},
		schema:   schemaObj(nil, nil),
	}
	tool := Chain(st, WithSchemaValidation())
	_, err := tool.Execute(context.Background(), `{not json}`)
	if err == nil || !containsStr(err.Error(), "malformed JSON") {
		t.Fatalf("expected malformed-JSON error, got: %v", err)
	}
}

func TestWithSchemaValidation_TypeMismatch(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "search"},
		schema:   schemaObj(nil, map[string]any{"q": map[string]any{"type": "string"}}),
	}
	tool := Chain(st, WithSchemaValidation())
	_, err := tool.Execute(context.Background(), `{"q":123}`)
	if err == nil || !containsStr(err.Error(), "expected string") {
		t.Fatalf("expected type-mismatch error, got: %v", err)
	}
}

// TestWithSchemaValidation_JSONTypeNames pins that mismatch errors name the
// JSON type the model sent, never a Go type like float64 or map[string]interface {}.
func TestWithSchemaValidation_JSONTypeNames(t *testing.T) {
	cases := []struct{ declared, args, want string }{
		{"integer", `{"p":"7"}`, "expected integer, got string"},
		{"string", `{"p":1.5}`, "expected string, got number"},
		{"string", `{"p":{"a":1}}`, "expected string, got object"},
		{"string", `{"p":[1]}`, "expected string, got array"},
		{"string", `{"p":true}`, "expected string, got boolean"},
		{"object", `{"p":"x"}`, "expected object, got string"},
	}
	for _, tc := range cases {
		st := &schemaTool{
			mockTool: mockTool{name: "t"},
			schema:   schemaObj(nil, map[string]any{"p": map[string]any{"type": tc.declared}}),
		}
		_, err := Chain(st, WithSchemaValidation()).Execute(context.Background(), tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want %q, got %v", tc.args, tc.want, err)
		}
	}
}

// TestWithSchemaValidation_DeterministicOrder pins that with several bad
// properties the first one by name is reported, every time.
func TestWithSchemaValidation_DeterministicOrder(t *testing.T) {
	props := map[string]any{}
	for _, n := range []string{"e", "c", "a", "d", "b"} {
		props[n] = map[string]any{"type": "string"}
	}
	st := &schemaTool{mockTool: mockTool{name: "t"}, schema: schemaObj(nil, props)}
	tool := Chain(st, WithSchemaValidation())
	for range 20 {
		_, err := tool.Execute(context.Background(), `{"a":1,"b":1,"c":1,"d":1,"e":1}`)
		if err == nil || !strings.Contains(err.Error(), `property "a"`) {
			t.Fatalf("want property \"a\" reported, got %v", err)
		}
	}
}

// TestWithSchemaValidation_NullOptional pins that null is accepted for an
// optional property (models use it for "absent") but rejected for a required one.
func TestWithSchemaValidation_NullOptional(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "t"},
		schema: schemaObj([]string{"q"}, map[string]any{
			"q":     map[string]any{"type": "string"},
			"limit": map[string]any{"type": "integer"},
		}),
	}
	tool := Chain(st, WithSchemaValidation())
	if _, err := tool.Execute(context.Background(), `{"q":"hi","limit":null}`); err != nil {
		t.Fatalf("null for optional property should pass, got: %v", err)
	}
	_, err := tool.Execute(context.Background(), `{"q":null}`)
	if err == nil || !strings.Contains(err.Error(), `property "q": expected string, got null`) {
		t.Fatalf("null for required property should fail, got: %v", err)
	}
}

func TestWithSchemaValidation_UnknownKeyAllowed(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "search"},
		schema:   schemaObj([]string{"q"}, map[string]any{"q": map[string]any{"type": "string"}}),
	}
	tool := Chain(st, WithSchemaValidation())
	_, err := tool.Execute(context.Background(), `{"q":"hi","extra":1}`)
	if err != nil {
		t.Fatalf("unknown keys should be allowed, got: %v", err)
	}
}

func TestWithSchemaValidation_NoSchemaPassthrough(t *testing.T) {
	st := &schemaTool{mockTool: mockTool{name: "free"}}
	tool := Chain(st, WithSchemaValidation())
	_, err := tool.Execute(context.Background(), `anything at all`)
	if err != nil {
		t.Fatalf("no-schema tools should passthrough, got: %v", err)
	}
}

func TestWithSchemaValidation_CachesSchema(t *testing.T) {
	st := &schemaTool{
		mockTool: mockTool{name: "search"},
		schema:   schemaObj([]string{"q"}, map[string]any{"q": map[string]any{"type": "string"}}),
	}
	tool := Chain(st, WithSchemaValidation())
	for i := 0; i < 5; i++ {
		if _, err := tool.Execute(context.Background(), `{"q":"hi"}`); err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
	}
	if n := st.schemaCalls.Load(); n != 1 {
		t.Fatalf("expected ParametersSchema called once, got %d", n)
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
