package agent

import (
	"context"
	"fmt"
	"slices"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// callLLMWithRetry runs callLLM through retryLoop. Returns the final
// content (the last non-empty attempt's), result, and (possibly
// retry-exhausted) error.
func (al *AgentLoop) callLLMWithRetry(ctx context.Context, st *iterationState, msgs []history.Message) (string, LLMResult, error) {
	a := &llmAttempt{al: al, st: st, msgs: msgs}
	err := al.retryLoop(ctx, st, "", a.call)
	return a.content, a.res, err
}

// llmAttempt carries one main-loop LLM call across retry attempts.
type llmAttempt struct {
	al      *AgentLoop
	st      *iterationState
	msgs    []history.Message
	content string
	res     LLMResult
}

func (a *llmAttempt) call(ctx context.Context) (bool, error) {
	content, res, emitted, err := a.al.callLLM(ctx, a.st, a.msgs)
	if content != "" {
		a.content = content
	}
	a.res = res
	return emitted, err
}

// handleFinalAnswer appends the assistant's final-answer message,
// runs the optional Reflect rounds, persists session history, and emits
// Done. Save precedes Done so adopters who read history on Done (auto-
// titling, chat-list refresh) observe the assistant message rather than
// racing the persistence write. Caller must return immediately after this.
func (al *AgentLoop) handleFinalAnswer(ctx context.Context, st *iterationState, msgs []history.Message, finalContent string) {
	msgs = append(msgs, history.Message{Role: "assistant", Content: finalContent})
	if al.Reflect > 0 && finalContent != "" {
		msgs[len(msgs)-1].Content = al.runReflectRounds(ctx, st, msgs, finalContent)
	}
	saveErr := al.saveSession(ctx, st.sessionKey, msgs)
	// Degraded precedes Done rather than replacing it: the answer is real
	// and consumers that gate on Done must still see it. No-op unless a
	// tool reported a partial success this Run.
	al.emitDegradedIfAny(ctx, st.sessionKey, st.streamChan)
	if saveErr != nil {
		// The answer streamed but is not on record: the next turn will not
		// see it, so the run ends in an error rather than Done.
		al.emit(ctx, st.sessionKey, st.streamChan, errEvent(saveErr))
		return
	}
	al.emit(ctx, st.sessionKey, st.streamChan, Event(DoneEvent{}))
}

// emitRunCostIfConfigured emits a RunCostEvent when the Run accumulated
// any accounting AND someone can act on it — either a PriceTable is
// configured, or a provider reported a real charge. Called from the
// deferred cleanup installed by installRunCostAccumulator so it fires
// on every terminal path — final answer, MaxIters cap, fatal LLM
// error — not just the success path.
//
// An adopter with neither a table nor a cost-reporting provider sees no
// event, exactly as before: usage alone is already on the wire as
// UsageEvent, and a RunCostEvent whose USD is always zero would be
// noise.
func (al *AgentLoop) emitRunCostIfConfigured(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent) {
	acc := runCostAccFromContext(ctx)
	if acc == nil {
		return
	}
	usage, usd := acc.snapshot()
	if usage == (TokenUsage{}) {
		return
	}
	if al.PriceTable == nil && usd == 0 {
		return
	}
	al.emit(ctx, sessionKey, streamChan, Event(RunCostEvent{
		Model: al.PriceModel,
		Usage: usage,
		USD:   usd,
	}))
}

// callLLM runs one LLM stream attempt. Returns the accumulated content,
// the structured LLMResult, whether any content event was emitted (used
// to gate retry safety), and the call error.
//
// Resets the speculation map at the start of each attempt so a retry
// never sees orphans from the prior attempt; cancels their ctxs so
// well-behaved tools abort immediately.
func (al *AgentLoop) callLLM(ctx context.Context, st *iterationState, msgs []history.Message) (string, LLMResult, bool, error) {
	st.specMu.Lock()
	for k, sm := range st.specMap {
		sm.cancel()
		// This entry will never be awaited, so the wave executor's
		// post-hook filing cannot happen for it. Report any degradation
		// now — the tool already ran and its side effects are real.
		reportOrphanedSpeculation(ctx, sm)
		delete(st.specMap, k)
	}
	clear(st.permVerdicts)
	st.specMu.Unlock()

	for _, h := range al.BeforeLLMHooks {
		if h == nil {
			continue
		}
		if err := h(ctx, st.sessionKey, estimateTokens(msgs)); err != nil {
			return "", LLMResult{}, false, err
		}
	}

	pChan := make(chan StreamEvent, llmProviderBuffer)
	drainer := newStreamDrainer(al, st, ctx)
	done := make(chan struct{})
	go drainer.drain(pChan, done)

	toolsForCall := al.selectToolsForCall(ctx, st.sessionKey, st.streamChan, msgs)
	st.reqMsgs, st.reqTools = msgs, toolsForCall
	msgsForLLM := al.buildMsgsForLLM(ctx, st.sessionKey, st.iteration, msgs)
	if al.RequestInvariant != nil {
		st.sentMessages = msgsForLLM
	}

	llmCtx := ctx
	if al.ThinkingBudget > 0 {
		llmCtx = WithThinkingBudget(ctx, al.ThinkingBudget)
	}
	res, err := al.LLM.GenerateStream(llmCtx, msgsForLLM, toolsForCall, pChan)
	close(pChan)
	<-done

	content := drainer.content()
	if content == "" {
		content = res.Content
	}
	al.recordUsage(ctx, st, res.Usage)
	return content, res, drainer.contentEmitted(), err
}

// recordUsage emits a UsageEvent and feeds the run-cost accumulator for one
// provider call. It runs whether or not the call failed: a call cut short
// by truncation or a mid-stream error was still billed for what it
// produced. A gateway can bill a call it reports no token counts for, so
// cost alone is enough to make the usage worth recording.
func (al *AgentLoop) recordUsage(ctx context.Context, st *iterationState, u TokenUsage) {
	if u.TotalTokens <= 0 && u.CostUSD <= 0 {
		return
	}
	al.emit(ctx, st.sessionKey, st.streamChan, Event(UsageEvent{Usage: u}))
	if acc := runCostAccFromContext(ctx); acc != nil {
		acc.add(u)
	}
}

// selectToolsForCall picks the tool registry presented to the LLM for
// the current call: starts from al.Tools, adds the exit_plan_mode
// sentinel when plan mode is active, then optionally narrows via
// ToolSelector. Selector errors fall back to the full registry with a
// thought event for visibility.
func (al *AgentLoop) selectToolsForCall(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent, msgs []history.Message) *tools.Registry {
	toolsForCall := al.Tools
	if al.IsPlanMode(sessionKey) {
		toolsForCall = withPlanModeTool(toolsForCall)
	}
	if al.ToolSelector != nil {
		query := latestUserMessage(msgs)
		if filtered, selErr := al.ToolSelector.SelectRegistry(ctx, query); selErr == nil && filtered != nil {
			toolsForCall = filtered
		} else if selErr != nil {
			al.emit(ctx, sessionKey, streamChan, Event(ThoughtEvent{
				Message: fmt.Sprintf("Tool selector error, falling back to full registry: %v", selErr),
			}))
		}
	}
	return toolsForCall
}

// buildMsgsForLLM produces the slice handed to LLM.GenerateStream by
// chaining the system-prompt augmentations (soft landing, tool chaining
// hint, plan mode hint, dynamic context) and stamping the AutoCacheSystem
// breakpoints when enabled. The returned slice is safe to pass to
// providers — the caller's msgs is never mutated even when the chain takes
// the alias fast path.
func (al *AgentLoop) buildMsgsForLLM(ctx context.Context, sessionKey string, iteration int, msgs []history.Message) []history.Message {
	owned := false
	if al.AutoCacheSystem {
		// The tail breakpoint goes on before the per-call injections,
		// which change from call to call and would break the prefix.
		msgs, owned = withTailCacheHint(msgs)
	}
	msgsForLLM := withSoftLandingHint(iteration, al.MaxIters, msgs)
	msgsForLLM = al.withMemoryNotesInSystem(ctx, msgsForLLM)
	msgsForLLM = al.withToolChainingHint(msgsForLLM)
	msgsForLLM = al.withPlanModeHint(sessionKey, msgsForLLM)
	msgsForLLM = al.withDynamicContext(ctx, sessionKey, msgsForLLM)
	if al.AutoCacheSystem && len(msgsForLLM) > 0 && msgsForLLM[0].Role == "system" && !msgsForLLM[0].CacheHint {
		// Copy before stamping unless the slice is already ours:
		// msgsForLLM can alias the input slice when no stage needed a
		// fresh allocation, and mutating the alias would leak CacheHint
		// into the caller's session-loaded slice.
		if !owned {
			msgsForLLM = slices.Clone(msgsForLLM)
		}
		msgsForLLM[0].CacheHint = true
	}
	return msgsForLLM
}

// withTailCacheHint returns msgs with CacheHint set on its last message,
// copying first, and reports whether it copied. A breakpoint on the newest
// stored message lets every call read the previous call's whole prefix
// from the prompt cache instead of re-sending the conversation at full
// price.
func withTailCacheHint(msgs []history.Message) ([]history.Message, bool) {
	if len(msgs) == 0 || msgs[len(msgs)-1].CacheHint {
		return msgs, false
	}
	out := slices.Clone(msgs)
	out[len(out)-1].CacheHint = true
	return out, true
}
