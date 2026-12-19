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
// runs the optional Reflect rounds, persists session history, and ends
// the run with Done. Save precedes Done so adopters who read history on
// Done (auto-titling, chat-list refresh) observe the assistant message
// rather than racing the persistence write. Returns the save error it
// ended the run with, nil on Done. Caller must return immediately after
// this.
func (al *AgentLoop) handleFinalAnswer(ctx context.Context, st *iterationState, msgs []history.Message, finalContent string) error {
	msgs = append(msgs, history.Message{Role: "assistant", Content: finalContent})
	if al.Reflect > 0 && finalContent != "" {
		msgs[len(msgs)-1].Content = al.runReflectRounds(ctx, st, msgs, finalContent)
	}
	// A failed save ends the run in an error rather than Done: the answer
	// streamed but is not on record, so the next turn will not see it.
	err := al.saveSession(ctx, st.sessionKey, msgs)
	al.emitTerminal(ctx, st.sessionKey, st.streamChan, err)
	return err
}

// emitRunCostIfConfigured emits a RunCostEvent when the Run accumulated
// any accounting AND someone can act on it — either a PriceTable is
// configured, or a provider reported a real charge. Called by
// emitTerminal just before the terminal event, and again from the
// deferred cleanup installed by installRunCostAccumulator as a catch-all;
// only the first call emits.
//
// An adopter with neither a table nor a cost-reporting provider sees no
// event, exactly as before: usage alone is already on the wire as
// UsageEvent, and a RunCostEvent whose USD is always zero would be
// noise.
func (al *AgentLoop) emitRunCostIfConfigured(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent) {
	acc := runCostAccFromContext(ctx)
	if acc == nil || !acc.claim() {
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
	st.discardSpeculations(ctx)
	st.specMu.Lock()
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

	toolsForCall := al.selectToolsForCall(ctx, st, msgs)
	st.reqMsgs, st.reqTools = msgs, toolsForCall
	msgsForLLM := al.buildMsgsForLLM(ctx, st.sessionKey, st.iteration, msgs)
	if al.RequestInvariant != nil {
		st.sentMessages = msgsForLLM
	}

	llmCtx := ctx
	if al.ThinkingBudget > 0 {
		llmCtx = WithThinkingBudget(llmCtx, al.ThinkingBudget)
	}
	if st.budget.closing {
		llmCtx = WithNoToolCalls(llmCtx)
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
// the current call: al.Tools, narrowed by the ToolSelector when one is set,
// plus exit_plan_mode while plan mode is active. The plan tool goes on after
// the selection, which would otherwise drop it and leave the model no way
// out of plan mode.
func (al *AgentLoop) selectToolsForCall(ctx context.Context, st *iterationState, msgs []history.Message) *tools.Registry {
	toolsForCall := al.Tools
	if al.ToolSelector != nil {
		if st.run.selection == nil {
			st.run.selection = al.runToolSelector(ctx, st, msgs)
		}
		toolsForCall = st.run.selection
	}
	if al.IsPlanMode(st.sessionKey) {
		toolsForCall = withPlanModeTool(toolsForCall, al.Tools)
	}
	return toolsForCall
}

// runToolSelector embeds the latest user message and returns the matching
// tools. A selector error falls back to the full registry, for the whole
// run, with a thought event for visibility.
func (al *AgentLoop) runToolSelector(ctx context.Context, st *iterationState, msgs []history.Message) *tools.Registry {
	filtered, err := al.ToolSelector.SelectRegistry(ctx, latestUserMessage(msgs))
	if err != nil {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
			Message: fmt.Sprintf("Tool selector error, falling back to full registry: %v", err),
		}))
		return al.Tools
	}
	return filtered
}

// buildMsgsForLLM produces the slice handed to LLM.GenerateStream by
// chaining the system-prompt augmentations (soft landing, tool chaining
// hint, plan mode hint, memory notes, dynamic context) and stamping the AutoCacheSystem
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
	// Hints go on before the memory notes: each hint is skipped when the
	// system prompt already carries its marker, and a note is model-written
	// text that may quote one. It also keeps the prefix that all users share
	// ahead of the per-scope part.
	msgsForLLM = al.withToolChainingHint(msgsForLLM)
	msgsForLLM = al.withPlanModeHint(sessionKey, msgsForLLM)
	msgsForLLM = al.withMemoryNotesInSystem(ctx, msgsForLLM)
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
