# Observability — OpenTelemetry traces & metrics

GopherAgent emits OpenTelemetry **traces** and **metrics** for the whole agent
run. One conversation turn is a single trace:

```
agent.run                       ← per turn (invoke_agent); session key + gopheragent.run.outcome
└── agent.iteration             ← per ReAct step
    ├── chat <model>            ← LLM call: latency + input/output token attrs
    ├── hitl.await_approval     ← time blocked on a human; gopheragent.hitl.decision
    └── execute_tool <name>     ← each tool: latency
        └── agent.run           ← sub-agent run (call_sub_agent / call_sql_agent)
```

The run span ends with `gopheragent.run.outcome` — one of `done`,
`max_iterations`, `tool_call_cap`, `loop_detected`, `cancelled`,
`hook_rejected`, `approval_pending`, `llm_error`, `error` — and an Error status
for failures (a `cancelled` user stop and an `approval_pending` pause stay
Unset). `hitl.await_approval` records `approved`, `denied`, `timed_out`, or
`cancelled`. Human approval time sits in
its own span, so it never inflates model or tool latency.

The core imports only the OpenTelemetry **API**, so instrumentation is a no-op
(and allocation-free) until you wire a provider. The SDK and OTLP exporters live
only in `pkg/telemetry/otelsetup`, so a library consumer that never enables
telemetry does not link them.

## Enable it

`otelsetup.Setup` builds an OTLP TracerProvider + MeterProvider and returns
ready-to-use handles plus a shutdown func. Endpoint and credentials follow the
standard `OTEL_*` environment variables. **Export is off until an endpoint is
configured** — an unconfigured process never dials a default collector, and the
returned `Tracer`/`Meter` are no-op handles (`tel.Enabled == false`).

| Variable | Values | Effect |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_{TRACES,METRICS}_ENDPOINT` | URL or host:port | Turns export on (generic or per signal) |
| `OTEL_EXPORTER_OTLP_PROTOCOL` / `OTEL_EXPORTER_OTLP_{TRACES,METRICS}_PROTOCOL` | `grpc` (default), `http/protobuf` | OTLP transport |
| `OTEL_TRACES_EXPORTER`, `OTEL_METRICS_EXPORTER` | `otlp` (default), `none` | Turn one signal off |
| `OTEL_SDK_DISABLED` | `true` | Kill switch — everything off |

`Config.Endpoint` / `Config.Protocol` take precedence over the environment.

When tracing is on, `Setup` installs the W3C **TraceContext + Baggage**
propagators globally. To make an agent run join the caller's distributed
trace, extract the inbound headers before calling the loop:

```go
ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
for ev := range loop.RunText(ctx, sessionKey, input) { /* ... */ }
```

`examples/demo` does this in its `withTraceContext` middleware.

```go
tel, shutdown, err := otelsetup.Setup(ctx, otelsetup.Config{ServiceName: "my-agent"})
if err != nil { /* ... */ }
defer shutdown(context.Background())
```

### The short way: one call

```go
tel, shutdown, err := otelsetup.Setup(ctx, otelsetup.Config{ServiceName: "my-agent"})
if err != nil { /* invalid OTEL_* configuration */ }
defer shutdown(context.Background())

tel.Instrument(loop, otelllm.WithSystem("anthropic"), otelllm.WithModel(model))
```

`Instrument` wires the loop (run/iteration spans, run metrics), its LLM (chat
spans, token metrics), and every registered tool (execute_tool spans) — for a
loop from `agent.New` or the YAML builder alike. Call it after the tools are
registered (tools registered later are named in a log warning on the loop's
first event); calling it twice is harmless. With no endpoint configured it does
nothing, so call it unconditionally and enable telemetry purely with env:

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=localhost:4317   # host:port or http://host:4317
```

The sections below show the same wiring piece by piece, for finer control.

### Loops built with `agent.New`

```go
llm := otelllm.NewProvider(p,
    otelllm.WithSystem("anthropic"), otelllm.WithModel(model),
    otelllm.WithTracer(tel.Tracer), otelllm.WithMeter(tel.Meter))

reg.Register(tools.Chain(myTool,
    oteltools.Instrument(oteltools.WithTracer(tel.Tracer), oteltools.WithMeter(tel.Meter))))

loop := agent.New(sm, reg, llm,
    agent.WithTracer(tel.Tracer), agent.WithMeter(tel.Meter))
```

### Loops built with the YAML builder

The builder takes no options, so wire the same three pieces via `Configure`
(on the loop) and `Use` (on the catalog):

```go
catalog.Use(oteltools.Instrument(
    oteltools.WithTracer(tel.Tracer), oteltools.WithMeter(tel.Meter)))

loop, _, _, _ := builder.BuildFromYAMLWithSession(path, catalog,
    otelllm.NewProvider(provider, otelllm.WithTracer(tel.Tracer), otelllm.WithMeter(tel.Meter)),
    hook, sm)

loop.Configure(agent.WithTracer(tel.Tracer), agent.WithMeter(tel.Meter))
```

## Run a backend locally

Grafana's OTel-LGTM image bundles an OTLP collector + Tempo (traces) +
Prometheus (metrics) + a Grafana UI:

```bash
docker run -d --name lgtm -p 3000:3000 -p 4317:4317 -p 4318:4318 grafana/otel-lgtm
export OTEL_EXPORTER_OTLP_ENDPOINT=localhost:4317
```

Grafana → http://localhost:3000 (admin/admin). The `examples/demo` app enables
export automatically when `OTEL_EXPORTER_OTLP_ENDPOINT` is set.

## Debugging a reported conversation

Every span carries the session identifier as `gopheragent.session.key`, and each
turn is one trace. To find what happened in a reported conversation, filter on
that attribute:

```
Tempo (TraceQL):   { .gopheragent.session.key = "<session-key>" }
Jaeger:            Tags → gopheragent.session.key=<session-key>
```

Open the trace to see the full `run → iteration → chat → tool` tree with
per-step latency. By default spans carry metadata, not payloads, to keep PII
and cost out of the telemetry backend — read the session history for exact
content, or opt in to content capture below.

## Content capture (opt-in)

To see *why* the model did something, record prompts, completions, and tool
payloads on the spans:

```bash
export OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true   # or span_only
```

or per component: `otelllm.WithContentCapture(true)` /
`oteltools.WithContentCapture(true)` (an explicit option overrides the env).

| Span | Attributes (GenAI semconv JSON) |
|---|---|
| `chat <model>` | `gen_ai.system_instructions`, `gen_ai.input.messages`, `gen_ai.output.messages` |
| `execute_tool <name>` | `gen_ai.tool.call.arguments`, `gen_ai.tool.call.result` |

Guardrails: each text field is truncated (default 8 KiB,
`WithContentMaxBytes`) *before* serialization so the JSON stays valid; the
input payload keeps the newest messages within a fixed budget; media bytes are
never recorded (only the part type and MIME); and nothing is serialized unless
the span is sampled. Treat a backend receiving captured content as holding user
data.

## Request-scoped attributes (tenant, user, …)

Set attributes once at the request boundary and every span of the turn —
run, iteration, chat, execute_tool, and sub-agent runs — carries them:

```go
ctx = spanattr.With(ctx,
    attribute.String("tenant.id", tenantID),
    attribute.String("enduser.id", userID))
for ev := range loop.RunText(ctx, sessionKey, input) { /* ... */ }
```

The span processor `otelsetup` installs does the stamping. Rules:

- **Spans only, never metrics** — per-tenant metric labels make series
  cardinality unbounded. Filter traces by tenant; aggregate metrics without it.
- **In-process only** — unlike W3C Baggage, `spanattr` values are never written
  to outbound headers.
- **Precedence** (lowest → highest): allowlisted baggage, `spanattr`, then the
  instrumentation's own attributes (a `spanattr` value can't spoof
  `gen_ai.tool.name`).
- **Inbound baggage is allowlisted** — set `otelsetup.Config{BaggageKeys:
  []string{"tenant.id"}}` to copy members an upstream service sent; other
  members are ignored, since baggage is caller-controlled.

## GenAI semantic conventions and the schema knob

The run span carries the GenAI `invoke_agent` attributes —
`gen_ai.operation.name=invoke_agent`, `gen_ai.conversation.id` (the session
key), and `gen_ai.agent.name` (set by `agent.WithAgentName`; the YAML builder
fills it from the agent's `name`) — so GenAI-aware backends recognize agent
runs. Sub-agents (`call_sub_agent`, `call_sql_agent`) nest as their own named
run span under the parent's `execute_tool` span. A worker loop you build inside
your own tool gets the same nesting with one option:

```go
worker := agent.New(sm, reg, llm,
    agent.WithTelemetryFromContext(ctx), // adopt the parent's tracer + meter instruments
    agent.WithAgentName("researcher"))
```

GenAI semconv is still experimental and renames things between releases, so the
emitted shape is selected by the standard `OTEL_SEMCONV_STABILITY_OPT_IN`
variable, resolved once at construction:

| | Default (legacy) | `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental` |
|---|---|---|
| Run span name | `agent.run` | `invoke_agent <agent name>` |
| Vendor on `chat` spans | `gen_ai.system` **and** `gen_ai.provider.name` | `gen_ai.provider.name` |
| Vendor metric label | `gen_ai.system` | `gen_ai.provider.name` |

The default never renames an existing span or splits a metric series, so
dashboards survive the upgrade; opt in when you migrate them.

A span that ended in an error carries `error.type`: a stable label for errors
the module classifies (`timeout`, `rate_limited`, `auth`, ...; see
`agent.ErrorType`), else the error's Go type. A `chat` span has
`gen_ai.usage.*` only when the provider reported usage, and with content
capture on, a call that broke off keeps the text streamed so far, with
`finish_reason` `error`.

## Metrics

Recorded on the meter; via the OTLP→Prometheus bridge the names gain the
conventional `_seconds` / `_total` suffixes:

| Instrument | Prometheus name | Labels |
|---|---|---|
| LLM call latency | `gen_ai_client_operation_duration_seconds` | `gen_ai.system` (legacy) or `gen_ai.provider.name` (latest), `gen_ai.request.model` |
| LLM token usage | `gen_ai_client_token_usage_total` | `gen_ai.token.type` = input\|output |
| Tool latency | `gopheragent_tool_execution_duration_seconds` | `gen_ai.tool.name` |
| Tool errors | `gopheragent_tool_errors_total` | `gen_ai.tool.name` |
| Iteration latency | `gopheragent_agent_iteration_duration_seconds` | — |
| Finished runs | `gopheragent_agent_runs_total` | `gopheragent.run.outcome`, `gen_ai.agent.name` |
| Run cost (USD) | `gopheragent_agent_cost_total` | `gen_ai.agent.name` |

Sub-agents record into the parent's instruments under a fixed
`gen_ai.agent.name` per worker type (`sub_agent`, `sql_agent`), so cost and
failure rate break down by worker. The name is a metric label, so
`WithAgentName` must come from static config — never model or user input (the
model-chosen sub-agent persona stays in the worker's session key on the span). Cost is
recorded when a `PriceTable` is set or the provider reports a per-call cost.

Duration histograms ship LLM-tuned explicit buckets (`0.01 … 81.92` s, the
GenAI-convention ladder) instead of the SDK's millisecond defaults, so
percentiles stay meaningful for second-scale LLM latencies.

### Starter PromQL

```promql
# LLM p95 latency
histogram_quantile(0.95, sum(rate(gen_ai_client_operation_duration_seconds_bucket[5m])) by (le))

# Token burn rate, input vs output
sum(rate(gen_ai_client_token_usage_total[5m])) by (gen_ai_token_type)

# Tool error rate
sum(rate(gopheragent_tool_errors_total[5m])) by (gen_ai_tool_name)
```

## Token-budget endpoint (no collector)

Independently of OTLP, a `BudgetTracker` exposes per-session tokens and dollars as a
Prometheus/OpenMetrics text endpoint:

```go
bt := agent.NewBudgetTracker(100_000) // tokens per session; bt.BudgetUSD caps dollars
loop := agent.New(sm, reg, provider, agent.WithBudget(bt))
http.Handle("/metrics", agentmetrics.Handler(bt))
```

## Per-Run cost

`RunCostEvent` fires once per Run — on every terminal path, not just the
success one — with rolled-up tokens and a dollar total. There are two ways it
gets a figure, and they compose:

```go
// Estimate from your own rates, for providers that bill silently.
loop := agent.New(sm, reg, provider,
    agent.WithPriceTable(agent.PriceTable{
        "claude-sonnet-4-6": {InputPerMTokens: 3, OutputPerMTokens: 15},
    }, "claude-sonnet-4-6"))
```

A provider that knows what it charged reports it directly instead, by setting
`CostUSD` on the `TokenUsage` it returns from `GenerateStream`. Gateways that
route across vendors typically do. No `PriceTable` is needed in that case — a
static table could not price them correctly anyway, since it cannot see which
model the gateway picked or which cache discounts applied.

Dollars resolve **per call**, then sum: a call that reported `CostUSD`
contributes that exact charge, and every other call is estimated from the
table. A Run that mixes both bills each call the best way available. Read
`RunCostEvent.Usage.CostUSD` to see how much of `USD` was billed rather than
estimated — equal means the total is exact, zero means it is all estimate.

With neither a table nor a reporting provider, no event fires; raw counts are
still on the wire as `UsageEvent`.

## Notes

- **Zero-cost when off:** no tracer/meter → decorators return the wrapped
  object unchanged, middleware is identity, and the loop opens no spans.
- **Sampling & cardinality:** at high volume set an OTel sampler
  (`OTEL_TRACES_SAMPLER=parentbased_traceidratio`,
  `OTEL_TRACES_SAMPLER_ARG=0.1`). The OTLP metrics do not carry `session_key`;
  the `agentmetrics` token endpoint does, so evict per-session keys if they are
  short-lived.
- **Lightweight alternative:** `telemetry.NewOTelHandler(tracer)` attaches via
  `loop.OnEvent` and produces coarse per-iteration spans without the decorator/
  middleware. Prefer the `WithTracer` path above for nested LLM/tool spans; the
  two are mutually exclusive.
- **Verify your wiring:** `pkg/telemetry/otelsetup/live_verify_test.go` is an
  `OTEL_LIVE`-gated end-to-end export test against a real collector.
