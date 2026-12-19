package agent

import (
	"context"
	"fmt"
	"maps"
	"sync"
)

// BudgetTracker enforces per-session budgets in tokens (Budget), dollars
// (BudgetUSD) or both. WithBudget wires it into an AgentLoop: Handler adds up
// the UsageEvent of each LLM call, and Guard, a BeforeLLMHook, denies new
// calls once the session has spent its budget.
//
// Spend lives in memory. To keep a cap across restarts, persist Usage (or
// Snapshot) and load it back with Charge.
//
// BudgetTracker is safe for concurrent use.
//
// Example:
//
//	bt := agent.NewBudgetTracker(0)
//	bt.BudgetUSD = 2.50 // per session
//	loop := agent.New(sm, reg, provider,
//	    agent.WithPriceTable(prices, model), agent.WithBudget(bt))
type BudgetTracker struct {
	// Budget is the maximum cumulative TotalTokens permitted per session.
	// A value of 0 disables enforcement (Guard always returns nil) but the
	// Handler still records usage so callers can inspect via Usage.
	Budget int

	// BudgetUSD is the maximum cumulative dollars permitted per session. A
	// cached prompt token counts in full against Budget but costs a fraction
	// of a fresh one, so this is the closer cap on spend. It needs priced
	// calls: a PriceTable, or a provider that reports its charge; otherwise
	// it never trips. 0 disables it. Set it before the tracker is in use.
	BudgetUSD float64

	mu    sync.RWMutex
	usage map[string]TokenUsage
}

// NewBudgetTracker returns a tracker enforcing a cumulative token ceiling per
// session. Pass 0 to record usage without denying calls.
func NewBudgetTracker(budget int) *BudgetTracker {
	return &BudgetTracker{
		Budget: budget,
		usage:  make(map[string]TokenUsage),
	}
}

// WithBudget enforces bt on the loop: it registers both bt.Handler, which
// counts, and bt.Guard, which denies. A nil bt is ignored.
func WithBudget(bt *BudgetTracker) Option {
	return func(al *AgentLoop) {
		if bt == nil {
			return
		}
		al.EventHandlers = append(al.EventHandlers, bt.Handler())
		al.BeforeLLMHooks = append(al.BeforeLLMHooks, bt.Guard())
	}
}

// Snapshot returns a copy of the per-session usage recorded by the tracker.
// CostUSD is each session's dollars, billed or estimated. The returned map is safe for the caller to read and mutate; it
// reflects the state at the moment of the call.
func (bt *BudgetTracker) Snapshot() map[string]TokenUsage {
	bt.mu.RLock()
	defer bt.mu.RUnlock()
	out := make(map[string]TokenUsage, len(bt.usage))
	maps.Copy(out, bt.usage)
	return out
}

// Handler returns an EventHandler that charges each UsageEvent to its
// session, in tokens and in dollars (UsageEvent.USD). Register it with
// loop.OnEvent, or use WithBudget.
func (bt *BudgetTracker) Handler() EventHandler {
	return func(_ context.Context, sessionKey string, ev StreamEvent) {
		p, ok := ev.Payload.(UsageEvent)
		if !ok {
			return
		}
		spent := p.Usage
		if p.USD > 0 {
			spent.CostUSD = p.USD
		}
		bt.Charge(sessionKey, spent)
	}
}

// Charge adds spent to a session's total, CostUSD being its dollars. Use it
// to load persisted spend at startup, or to bill work done outside the loop.
// A negative or non-finite CostUSD is ignored, so a buggy provider can
// neither refund a session nor break its dollar total.
func (bt *BudgetTracker) Charge(sessionKey string, spent TokenUsage) {
	bt.mu.Lock()
	defer bt.mu.Unlock()
	cur := bt.usage[sessionKey]
	cur.PromptTokens += spent.PromptTokens
	cur.CompletionTokens += spent.CompletionTokens
	cur.TotalTokens += spent.TotalTokens
	cur.CacheReadTokens += spent.CacheReadTokens
	cur.CacheWriteTokens += spent.CacheWriteTokens
	cur.CostUSD += validUSD(spent.CostUSD)
	bt.usage[sessionKey] = cur
}

// Guard returns a BeforeLLMHook that denies the next LLM call once the
// session's spend reaches Budget or BudgetUSD, with an error wrapping
// ErrBudgetExhausted. Append it to loop.BeforeLLMHooks, or use WithBudget;
// without the Handler it has nothing to count and never denies.
func (bt *BudgetTracker) Guard() BeforeLLMHook {
	return func(_ context.Context, sessionKey string, _ int) error {
		if bt.Budget <= 0 && bt.BudgetUSD <= 0 {
			return nil
		}
		spent := bt.Usage(sessionKey)
		if bt.Budget > 0 && spent.TotalTokens >= bt.Budget {
			return fmt.Errorf("%w for session %q (spent %d of %d tokens)", ErrBudgetExhausted, sessionKey, spent.TotalTokens, bt.Budget)
		}
		if bt.BudgetUSD > 0 && spent.CostUSD >= bt.BudgetUSD {
			return fmt.Errorf("%w for session %q (spent $%.4f of $%.4f)", ErrBudgetExhausted, sessionKey, spent.CostUSD, bt.BudgetUSD)
		}
		return nil
	}
}

// Usage returns a snapshot of the recorded token usage for a session.
// Returns the zero value when the session has no usage yet.
func (bt *BudgetTracker) Usage(sessionKey string) TokenUsage {
	bt.mu.RLock()
	defer bt.mu.RUnlock()
	return bt.usage[sessionKey]
}

// Reset clears the recorded usage for a session, allowing it to start fresh
// against the budget. Reset with an empty string clears every session.
func (bt *BudgetTracker) Reset(sessionKey string) {
	bt.mu.Lock()
	defer bt.mu.Unlock()
	if sessionKey == "" {
		bt.usage = make(map[string]TokenUsage)
		return
	}
	delete(bt.usage, sessionKey)
}

// Rewind subtracts the given TokenUsage from a session's accumulated total,
// effectively refunding tokens that were charged but won't be billed.
//
// Use cases:
//   - The user cancels a turn that was already mid-stream; the tokens that
//     reached the provider get charged but the partial output is discarded.
//     Refund so the user isn't double-billed against their cap.
//   - Regenerate replaces a prior answer; the old answer's tokens stop
//     counting against the live budget once the new turn lands.
//   - Sub-agent worker failed cleanly and the parent decides not to retry;
//     refund so the parent's session budget doesn't burn capacity on a
//     dropped result.
//
// To refund a whole run, pass its RunCostEvent.Usage with CostUSD set to
// RunCostEvent.USD, which includes estimated dollars.
//
// Floors at zero per field so a buggy caller can't push the counter negative
// (which would then under-count future legitimate usage). Refunding a session
// that has no recorded usage is a no-op.
//
// Safe for concurrent use.
func (bt *BudgetTracker) Rewind(sessionKey string, refund TokenUsage) {
	if sessionKey == "" {
		return
	}
	bt.mu.Lock()
	defer bt.mu.Unlock()
	cur, ok := bt.usage[sessionKey]
	if !ok {
		return
	}
	cur.PromptTokens = subFloorZero(cur.PromptTokens, refund.PromptTokens)
	cur.CompletionTokens = subFloorZero(cur.CompletionTokens, refund.CompletionTokens)
	cur.TotalTokens = subFloorZero(cur.TotalTokens, refund.TotalTokens)
	cur.CacheReadTokens = subFloorZero(cur.CacheReadTokens, refund.CacheReadTokens)
	cur.CacheWriteTokens = subFloorZero(cur.CacheWriteTokens, refund.CacheWriteTokens)
	cur.CostUSD = subFloorZeroFloat(cur.CostUSD, refund.CostUSD)
	bt.usage[sessionKey] = cur
}

// subFloorZero returns max(a-b, 0). Inlined helper so the three-field
// Rewind body stays readable.
func subFloorZero(a, b int) int {
	if b >= a {
		return 0
	}
	return a - b
}

// subFloorZeroFloat is subFloorZero for the dollar field. A separate
// function rather than a generic over cmp.Ordered: the int and float
// counters are refunded under the same rule but a shared signature would
// invite callers to floor arbitrary numeric state through here.
func subFloorZeroFloat(a, b float64) float64 {
	if b >= a {
		return 0
	}
	return a - b
}
