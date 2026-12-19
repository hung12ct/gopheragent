package agent

import (
	"cmp"
	"context"
	"math"
	"sync"
)

// ModelPricing carries per-million-token rates for one model. Adopters
// populate from their provider's pricing page; the library treats the
// numbers as opaque floats and multiplies through.
//
// Both rates are dollars per million tokens (e.g. Claude Sonnet at
// $3 in / $15 out is ModelPricing{InputPerMTokens: 3, OutputPerMTokens: 15}).
//
// Prompt tokens served from or written to the provider's prompt cache
// (TokenUsage.CacheReadTokens / CacheWriteTokens) are priced at the input
// rate times CacheReadMultiplier / CacheWriteMultiplier. Zero selects
// DefaultCacheReadMultiplier / DefaultCacheWriteMultiplier, Anthropic's
// 5-minute cache rates; OpenAI and Gemini bill cache writes at the plain
// input rate, so set CacheWriteMultiplier to 1 for them.
//
// The cache-read rate differs by model, and reads dominate a tool loop, so
// take it from the pricing page rather than rely on the default. As of
// 2026-12 Claude Opus 5.5 and Sonnet 5.5 bill reads at 0.05 times the input
// rate, Claude Fable 5.1 / 5.2 and Mythos 5.1 / 5.2 at 0.025; the default
// would estimate those reads at two and four times their price.
type ModelPricing struct {
	InputPerMTokens      float64
	OutputPerMTokens     float64
	CacheReadMultiplier  float64
	CacheWriteMultiplier float64
}

// Default cache multipliers applied when ModelPricing leaves them zero.
const (
	DefaultCacheReadMultiplier  = 0.1
	DefaultCacheWriteMultiplier = 1.25
)

// PriceTable maps a canonical model name to its pricing. Lookups are by
// exact key; adopters use whatever string they like (the provider's
// canonical name, an internal tier label) as long as it matches the
// AgentLoop.PriceModel setting.
type PriceTable map[string]ModelPricing

// charge returns the dollar cost of one call: what the provider billed, else
// the table's estimate. Resolving per call rather than once over a rollup
// keeps a Run that mixes backends right — a router fanning out to a gateway
// that prices its own calls and a vendor that does not would otherwise
// charge table rates over tokens already billed, or drop the estimate for
// the calls that reported nothing.
func (pt PriceTable) charge(model string, u TokenUsage) float64 {
	if billed := validUSD(u.CostUSD); billed > 0 {
		return billed
	}
	return pt.Compute(model, u)
}

// validUSD returns usd, or 0 ("not reported") when it is negative, NaN or
// infinite: a buggy provider must not surface a credit, nor poison a sum.
func validUSD(usd float64) float64 {
	if usd > 0 && !math.IsInf(usd, 1) {
		return usd
	}
	return 0
}

// Compute returns the dollar cost of usage under the named model's
// pricing, or zero when the model is unknown to the table. Negative
// inputs are clamped to zero so a buggy accumulator can't surface a
// "credit" event.
func (pt PriceTable) Compute(model string, usage TokenUsage) float64 {
	if pt == nil {
		return 0
	}
	p, ok := pt[model]
	if !ok {
		return 0
	}
	in := max(usage.PromptTokens, 0)
	read := min(max(usage.CacheReadTokens, 0), in)
	write := min(max(usage.CacheWriteTokens, 0), in-read)
	out := max(usage.CompletionTokens, 0)
	weighted := float64(in-read-write) +
		float64(read)*cmp.Or(p.CacheReadMultiplier, DefaultCacheReadMultiplier) +
		float64(write)*cmp.Or(p.CacheWriteMultiplier, DefaultCacheWriteMultiplier)
	return (weighted*p.InputPerMTokens + float64(out)*p.OutputPerMTokens) / 1_000_000
}

// pricingKey is the ctx-value key carrying the parent loop's pricing to the
// sub-agent tools it runs.
type pricingKey struct{}

type pricing struct {
	table PriceTable
	model string
}

// WithPricingFromContext gives a sub-agent's loop the PriceTable and model of
// the loop running the current tool, so the usage it forwards carries dollars
// and counts against the parent's BudgetTracker.BudgetUSD. A worker on
// another model is estimated at the parent's rates unless its provider
// reports its own charge. It changes nothing when the parent has no table.
func WithPricingFromContext(ctx context.Context) Option {
	p, ok := ctx.Value(pricingKey{}).(pricing)
	return func(al *AgentLoop) {
		if ok {
			al.PriceTable, al.PriceModel = p.table, p.model
		}
	}
}

// runCostKey is the ctx-value key for the per-Run usage accumulator.
type runCostKey struct{}

// runCostAcc accumulates TokenUsage across every LLM call inside one
// Run. The handleFinalAnswer path reads the totals and emits a
// RunCostEvent right before DoneEvent. Concurrency: callLLM is single-
// threaded per Run today, but the mutex keeps the contract safe in
// case a future speculation path emits Usage from a worker goroutine.
type runCostAcc struct {
	mu    sync.Mutex
	usage TokenUsage
	usd   float64

	// claimed is set once the Run's RunCostEvent has been considered,
	// so whichever terminal path runs first is the only one to emit it.
	claimed bool
}

// add records one call's usage and its resolved dollar cost.
func (a *runCostAcc) add(u TokenUsage, usd float64) {
	a.mu.Lock()
	a.usage.PromptTokens += u.PromptTokens
	a.usage.CompletionTokens += u.CompletionTokens
	a.usage.TotalTokens += u.TotalTokens
	a.usage.CacheReadTokens += u.CacheReadTokens
	a.usage.CacheWriteTokens += u.CacheWriteTokens
	a.usage.CostUSD += u.CostUSD
	a.usd += usd
	a.mu.Unlock()
}

// claim reports whether this is the first claim on the Run's cost event.
func (a *runCostAcc) claim() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	first := !a.claimed
	a.claimed = true
	return first
}

// snapshot returns the accumulated usage and the resolved dollar total.
func (a *runCostAcc) snapshot() (TokenUsage, float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.usage, a.usd
}

func withRunCostAcc(ctx context.Context, acc *runCostAcc) context.Context {
	return context.WithValue(ctx, runCostKey{}, acc)
}

func runCostAccFromContext(ctx context.Context) *runCostAcc {
	v, _ := ctx.Value(runCostKey{}).(*runCostAcc)
	return v
}

// installRunCostAccumulator stashes a fresh accumulator on ctx and
// returns it alongside a cleanup callback that emits RunCostEvent at
// the end of the Run. Caller pattern:
//
//	ctx, emitCost := al.installRunCostAccumulator(ctx, sessionKey, streamChan)
//	defer emitCost()
//
// The accumulator is installed unconditionally, including when
// PriceTable is nil. It used to be gated on the table, which silently
// dropped the exact figure reported by providers that bill per call —
// precisely the adopters who configure no table because they do not
// need to estimate. Whether a provider reports a cost is not knowable
// before the first call, and there is no config knob to gate on, so
// the cost is one small struct and one ctx value per Run against a Run
// that makes at least one network call. Deliberate, same reasoning as
// installDegradationAccumulator.
//
// Every Run entry point that drives iterateMessages (runLogicLoop,
// continueLogicLoop) must call this so MaxIters /
// MaxToolCallsPerRun / fatal-error terminal paths all emit the
// cost rollup, not just the final-answer success path.
func (al *AgentLoop) installRunCostAccumulator(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent) (context.Context, func()) {
	ctx = withRunCostAcc(ctx, &runCostAcc{})
	return ctx, func() {
		al.emitRunCostIfConfigured(ctx, sessionKey, streamChan)
	}
}
