package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
	"unicode/utf8"
)

// Middleware wraps a Tool to add cross-cutting behaviour (logging, timing, rate limiting…).
// Pattern: each Middleware receives the next Tool in the chain and returns a decorated Tool.
type Middleware func(next Tool) Tool

// Chain applies middlewares to t in declaration order: the first middleware is the outermost
// wrapper (called first on Execute). Equivalent to A(B(C(t))) for Chain(t, A, B, C).
func Chain(t Tool, mws ...Middleware) Tool {
	for i := len(mws) - 1; i >= 0; i-- {
		t = mws[i](t)
	}
	return t
}

// wrappedTool delegates Descriptor to its embedded Tool but overrides Execute.
type wrappedTool struct {
	Tool
	executeFn func(ctx context.Context, argsJSON string) (Result, error)
}

func (w *wrappedTool) Execute(ctx context.Context, argsJSON string) (Result, error) {
	return w.executeFn(ctx, argsJSON)
}

// LoggingOption customizes WithLogging. Use the With* helpers below.
type LoggingOption func(*loggingConfig)

type loggingConfig struct {
	extractor       func(context.Context) []slog.Attr
	successLevel    slog.Level
	successLevelSet bool
	argsTruncate    int
}

// WithSuccessLevel sets the slog level for the entry ("tool call") and
// successful exit ("tool ok") log lines. Errors always log at slog.LevelError
// regardless. Default is slog.LevelInfo. Demote to slog.LevelDebug in
// production to keep error visibility while silencing healthy traffic:
//
//	tools.WithLogging(prodLogger, tools.WithSuccessLevel(slog.LevelDebug))
func WithSuccessLevel(level slog.Level) LoggingOption {
	return func(c *loggingConfig) {
		c.successLevel = level
		c.successLevelSet = true
	}
}

// WithArgsTruncation caps the args string included on the entry log line at
// maxBytes; longer args are replaced with their prefix plus a length marker.
// 0 (default) disables truncation. Use to keep log lines bounded when tools
// accept large blobs (image data URIs, multi-KB SQL, etc).
func WithArgsTruncation(maxBytes int) LoggingOption {
	return func(c *loggingConfig) { c.argsTruncate = maxBytes }
}

// WithContextExtractor lets adopters surface ctx-scoped values (trace_id,
// user_id, request tags) on every tool log line without writing a custom
// slog.Handler bridge. The extractor runs on every Execute and its attrs are
// appended to the entry/exit log records. nil extractors are a no-op.
//
//	tools.WithLogging(logger,
//	    tools.WithContextExtractor(func(ctx context.Context) []slog.Attr {
//	        return []slog.Attr{
//	            slog.String("trace_id", trace.SpanContextFromContext(ctx).TraceID().String()),
//	            slog.String("user_id", auth.UserIDFromContext(ctx)),
//	        }
//	    }),
//	)
func WithContextExtractor(fn func(context.Context) []slog.Attr) LoggingOption {
	return func(c *loggingConfig) { c.extractor = fn }
}

// WithLogging logs each tool call and result via slog. The tool-call
// correlation ID set by the agent loop (see ToolCallIDFromContext) is included
// on entry and exit so log scrapers can pair them reliably even when
// SpeculativeTools=true interleaves parallel calls.
//
//	if err := reg.Register(tools.Chain(myTool, tools.WithLogging(slog.Default()))); err != nil {
//	    return err
//	}
//
// Pair with WithContextExtractor to surface trace IDs, tenant tags, etc.
func WithLogging(logger *slog.Logger, opts ...LoggingOption) Middleware {
	cfg := &loggingConfig{successLevel: slog.LevelInfo}
	for _, opt := range opts {
		opt(cfg)
	}
	if !cfg.successLevelSet {
		cfg.successLevel = slog.LevelInfo
	}
	return func(next Tool) Tool {
		name := next.Descriptor().Name
		return &wrappedTool{
			Tool: next,
			executeFn: func(ctx context.Context, argsJSON string) (Result, error) {
				attrs := []slog.Attr{
					slog.String("tool", name),
					slog.String("tool_call_id", ToolCallIDFromContext(ctx)),
				}
				if cfg.extractor != nil {
					attrs = append(attrs, cfg.extractor(ctx)...)
				}
				start := time.Now()
				logger.LogAttrs(ctx, cfg.successLevel, "tool call", append(attrs, slog.String("args", truncateArgs(argsJSON, cfg.argsTruncate)))...)
				result, err := next.Execute(ctx, argsJSON)
				exitAttrs := append(attrs, slog.Int64("duration_ms", time.Since(start).Milliseconds()))
				if err != nil {
					logger.LogAttrs(ctx, slog.LevelError, "tool error", append(exitAttrs, slog.Any("error", err))...)
				} else {
					logger.LogAttrs(ctx, cfg.successLevel, "tool ok", append(exitAttrs, slog.Int("result_bytes", len(result.Text)))...)
				}
				return result, err
			},
		}
	}
}

// truncateArgs returns args unchanged when maxBytes is 0 or the string fits;
// otherwise it returns the prefix plus a length marker so log scrapers can
// see how much was elided without scanning the full payload. The cut backs
// off to a rune boundary so the prefix stays valid UTF-8.
func truncateArgs(args string, maxBytes int) string {
	if maxBytes <= 0 || len(args) <= maxBytes {
		return args
	}
	for maxBytes > 0 && !utf8.RuneStart(args[maxBytes]) {
		maxBytes--
	}
	return args[:maxBytes] + fmt.Sprintf("...(truncated, %d bytes total)", len(args))
}

// WithTiming calls onDone with the tool name, wall-clock duration, and error after each
// Execute call. Zero external dependencies — wire to any metrics system:
//
//	tools.WithTiming(func(name string, d time.Duration, err error) {
//	    prometheus.ObserveToolLatency(name, d.Seconds())
//	})
func WithTiming(onDone func(toolName string, d time.Duration, err error)) Middleware {
	return func(next Tool) Tool {
		name := next.Descriptor().Name
		return &wrappedTool{
			Tool: next,
			executeFn: func(ctx context.Context, argsJSON string) (Result, error) {
				start := time.Now()
				result, err := next.Execute(ctx, argsJSON)
				onDone(name, time.Since(start), err)
				return result, err
			},
		}
	}
}

// WithTimeout wraps each Execute call with a per-call deadline.
// The parent context's deadline, if shorter, still takes precedence.
//
// A failure caused by this middleware's own deadline is wrapped so the
// error names the elapsed budget and satisfies errors.Is(err, ErrTimeout).
// An outer deadline or a cancellation is left untouched: the tool did not
// exceed *its* budget, and reporting otherwise would misattribute a turn
// the caller cut short. The wrapped error still unwraps to whatever the
// tool returned, so existing context.DeadlineExceeded matches keep working.
func WithTimeout(d time.Duration) Middleware {
	return func(next Tool) Tool {
		return &wrappedTool{
			Tool: next,
			executeFn: func(ctx context.Context, argsJSON string) (Result, error) {
				tCtx, cancel := context.WithTimeoutCause(ctx, d, DeadlineCause("tool call", d))
				defer cancel()
				result, err := next.Execute(tCtx, argsJSON)
				if err != nil && TimedOut(tCtx) {
					return result, fmt.Errorf("%w: %w", context.Cause(tCtx), err)
				}
				return result, err
			},
		}
	}
}

// WithRateLimit throttles tool execution to at most rps calls per second.
// Excess calls are delayed (not dropped) and respect context cancellation.
// A call takes a slot only when one is free, under a lock, and otherwise
// waits until the next slot and tries again: a concurrent burst (one
// parallel tool wave) is spread out, and a call cancelled while waiting
// holds nothing, so it never delays the calls after it.
// Each application of this middleware creates an independent rate limiter,
// so applying it separately to each tool gives per-tool limits.
func WithRateLimit(rps float64) Middleware {
	if rps <= 0 {
		return func(next Tool) Tool { return next }
	}
	return func(next Tool) Tool {
		interval := time.Duration(float64(time.Second) / rps)
		var mu sync.Mutex
		var nextSlot time.Time

		// take claims the slot if it is free and otherwise reports how long
		// until it is.
		take := func() time.Duration {
			mu.Lock()
			defer mu.Unlock()
			now := time.Now()
			if wait := nextSlot.Sub(now); wait > 0 {
				return wait
			}
			nextSlot = now.Add(interval)
			return 0
		}
		return &wrappedTool{
			Tool: next,
			executeFn: func(ctx context.Context, argsJSON string) (Result, error) {
				for wait := take(); wait > 0; wait = take() {
					timer := time.NewTimer(wait)
					select {
					case <-timer.C:
					case <-ctx.Done():
						timer.Stop()
						return Result{}, fmt.Errorf("tools: rate limit wait cancelled: %w", ctx.Err())
					}
				}
				return next.Execute(ctx, argsJSON)
			},
		}
	}
}

// WithSchemaValidation validates argsJSON against the tool's ToolDescriptor.Parameters
// before delegating to Execute. It implements a practical subset of JSON
// Schema: JSON well-formedness, object-type check, required-property check,
// and per-property primitive-type check (string / number / integer / boolean
// / array / object / null). Unknown properties are accepted (draft-07 default).
// No enum, pattern, minimum, additionalProperties, $ref, or nested property
// recursion beyond the top level.
//
// null is accepted for a property not listed in Required (models send it to
// mean "absent"); a required property set to null still fails.
//
// Mismatches are reported with JSON type names (e.g. "expected integer, got
// string") and properties are checked in name order, so the error text is
// stable across runs.
//
// Tools whose Descriptor().Parameters is a zero value (no type, no
// properties, no required) are returned unwrapped.
//
// The schema is captured and compiled once per wrap so Descriptor() is not
// re-read and no schema work is repeated per call.
func WithSchemaValidation() Middleware {
	return func(next Tool) Tool {
		desc := next.Descriptor()
		v := compileSchemaValidator(desc.Name, desc.Parameters)
		if v == nil {
			return next
		}
		return &wrappedTool{
			Tool: next,
			executeFn: func(ctx context.Context, argsJSON string) (Result, error) {
				if err := v.validate(argsJSON); err != nil {
					return Result{}, err
				}
				return next.Execute(ctx, argsJSON)
			},
		}
	}
}

// propCheck is one top-level property with a declared primitive JSON type.
// optional properties accept null: models send it to mean "absent".
type propCheck struct {
	name     string
	declared string
	optional bool
}

// schemaValidator is the wrap-time compiled form of a ToolSchema.
type schemaValidator struct {
	tool     string
	object   bool
	required []string
	props    []propCheck // sorted by name
}

// compileSchemaValidator precomputes the checks for schema. It returns nil
// when the schema is empty and validation is a no-op.
func compileSchemaValidator(tool string, schema ToolSchema) *schemaValidator {
	if schema.Type == "" && len(schema.Properties) == 0 && len(schema.Required) == 0 {
		return nil
	}
	v := &schemaValidator{tool: tool, object: schema.Type == "object", required: schema.Required}
	if !v.object {
		return v
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Properties)) {
		defMap, ok := schema.Properties[name].(map[string]any)
		if !ok {
			continue
		}
		declared, _ := defMap["type"].(string)
		if !knownJSONType(declared) {
			continue
		}
		v.props = append(v.props, propCheck{name: name, declared: declared, optional: !slices.Contains(schema.Required, name)})
	}
	return v
}

// validate checks argsJSON against the compiled schema. Top-level values are
// kept as raw bytes and classified by their first byte, so nested values are
// never decoded.
func (v *schemaValidator) validate(argsJSON string) error {
	if !v.object {
		var raw json.RawMessage
		if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
			return fmt.Errorf("tools: schema validation failed for %s: malformed JSON: %w", v.tool, err)
		}
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(argsJSON), &obj); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return fmt.Errorf("tools: schema validation failed for %s: expected JSON object", v.tool)
		}
		return fmt.Errorf("tools: schema validation failed for %s: malformed JSON: %w", v.tool, err)
	}
	if obj == nil {
		return fmt.Errorf("tools: schema validation failed for %s: expected JSON object", v.tool)
	}
	for _, req := range v.required {
		if _, present := obj[req]; !present {
			return fmt.Errorf("tools: schema validation failed for %s: missing required property %q", v.tool, req)
		}
	}
	for _, p := range v.props {
		raw, present := obj[p.name]
		if !present {
			continue
		}
		got := jsonKind(raw)
		if got == "null" && p.optional {
			continue
		}
		if !matchJSONType(p.declared, got) {
			return fmt.Errorf("tools: schema validation failed for %s: property %q: expected %s, got %s", v.tool, p.name, p.declared, got)
		}
	}
	return nil
}

// knownJSONType reports whether declared is a JSON Schema primitive type
// name the validator checks. Other declarations are accepted unchecked.
func knownJSONType(declared string) bool {
	switch declared {
	case "string", "number", "integer", "boolean", "array", "object", "null":
		return true
	}
	return false
}

// jsonKind returns the JSON type name of a well-formed raw JSON value from
// its first non-space byte.
func jsonKind(raw json.RawMessage) string {
	for _, c := range raw {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			return "string"
		case '{':
			return "object"
		case '[':
			return "array"
		case 't', 'f':
			return "boolean"
		case 'n':
			return "null"
		default:
			return "number"
		}
	}
	return "null"
}

// matchJSONType reports whether a value of JSON type got satisfies the
// declared JSON Schema type. "integer" accepts any number (whole-number check
// deferred to the tool itself).
func matchJSONType(declared, got string) bool {
	return declared == got || (declared == "integer" && got == "number")
}
