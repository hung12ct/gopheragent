package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// newToolCallID returns an opaque hex correlation ID for one tool dispatch.
// Distinct from PendingToolCall.ID — providers like Gemini reuse tool names
// as their call ID, which collides for parallel calls of the same tool.
func newToolCallID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// defaultMaxParallelToolCalls bounds concurrent tool execution within one
// dependency wave. Wide fan-outs are the pathological case this exists for:
// a model asking for 40 calls at once would otherwise open 40 sockets or
// spawn 40 subprocesses. Waves are usually smaller than this, so the cap is
// invisible in normal operation.
const defaultMaxParallelToolCalls = 8

// toolCallSemaphore returns a buffered channel bounding wave concurrency, or
// nil when no cap applies — an unlimited setting, or a wave already at or
// below the cap, both skip the channel and its send/receive pair entirely.
func (al *AgentLoop) toolCallSemaphore(waveSize int) chan struct{} {
	n := al.MaxParallelToolCalls
	if n <= 0 || waveSize <= n {
		return nil
	}
	return make(chan struct{}, n)
}

// executeToolWaves runs the scheduled tool calls in dependency waves.
// Substitution of <output_of:...> references happens just-in-time at the
// start of each wave; failed substitutions short-circuit with a synthesized
// tool-error result. After each wave the anti-loop detector checks its calls
// in call order (detectLoops); a kill ends the wave loop.
//
// ws may arrive seeded with results from an earlier run (see Resume); calls
// that already have a result are skipped, and scheduling still sees the
// whole turn so references to those results keep their order. A wave that
// leaves any call awaiting a deferred approval ends execution: later waves
// may depend on it, and Resume runs them once the approval is answered. Only
// results given to ResumeWithResults are still recorded, so none is lost.
func (al *AgentLoop) executeToolWaves(ctx context.Context, st *iterationState, ws *waveState, scheduled []PendingToolCall) {
	waves, schedErr := toolWaves(scheduled)
	if schedErr != nil {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
			Message: fmt.Sprintf("Tool scheduler: %v — running all calls in one wave.", schedErr),
		}))
	}

	for i, wave := range waves {
		wave = ws.unfinished(wave)
		var answeredDups []gatedDuplicate
		if len(ws.pending) > 0 {
			wave, answeredDups = st.answeredIn(ws, wave)
		}
		substitutedWave := substituteWaveArgs(ws, wave, func(toolName string, subErr error) {
			al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
				Message: fmt.Sprintf("Tool scheduler: substitution for %q failed: %v — skipping execution.", toolName, subErr),
			}))
		})

		dispatch, dups := al.splitGatedDuplicates(ctx, st, substitutedWave)
		sem := al.toolCallSemaphore(len(dispatch))
		var wg sync.WaitGroup
		for _, tc := range dispatch {
			wg.Add(1)
			go func(tCall PendingToolCall) {
				defer wg.Done()
				if sem != nil {
					sem <- struct{}{}
					defer func() { <-sem }()
				}
				al.executeToolCall(ctx, st, ws, tCall)
			}(tc)
		}
		wg.Wait()
		ws.copyDuplicateResults(dups)
		ws.copyDuplicateResults(answeredDups)
		al.detectLoops(ctx, st, ws, wave)

		if ws.fatalErr != nil {
			break
		}
		if len(ws.pending) > 0 {
			if len(st.answers) == 0 {
				break
			}
			continue // recordToolTurn saves the turn
		}
		if i < len(waves)-1 && !al.checkpointWave(ctx, st, ws) {
			break
		}
	}
}

// toolWaves schedules calls into dependency waves. Calls that cannot be
// scheduled come back as one wave, with the reason.
func toolWaves(calls []PendingToolCall) ([][]PendingToolCall, error) {
	waves, err := scheduleToolCalls(calls)
	if err != nil {
		return [][]PendingToolCall{calls}, err
	}
	return waves, nil
}

// checkpointWave saves the turn with the results recorded so far before the
// next wave runs, so a crash in a later wave does not lose work that already
// happened. The last wave is not checkpointed: recordToolTurn saves the whole
// turn right after. A failed checkpoint ends the turn (reported false, with
// ws.fatalErr set) like any failed save: the next wave's side effects would
// have nothing on record. Saves per wave rather than per call because File
// and MySQL backends rewrite the whole session.
func (al *AgentLoop) checkpointWave(ctx context.Context, st *iterationState, ws *waveState) bool {
	if ws.base == nil {
		return true
	}
	msgs := appendToolResultsInOrder(slices.Clip(ws.base), ws.calls, ws.toolMsgs)
	if err := al.saveSession(ctx, st.sessionKey, msgs); err != nil {
		ws.fatalErr = err
		return false
	}
	return true
}

// gatedDuplicate is a confirmation-gated call that repeats an earlier call
// in the same wave with identical arguments; it reuses the leader's result.
type gatedDuplicate struct {
	call     PendingToolCall
	leaderID string
}

// splitGatedDuplicates removes gated calls that repeat an earlier call in
// the wave with the same name and canonical args. Models occasionally emit
// the same gated call twice in one turn; gating each one asks the user the
// same question twice and, once approved, runs the side effect twice.
// Ungated calls are left alone so read-only fan-out keeps its existing
// behavior. st is nil outside a run (see approvalsIn).
func (al *AgentLoop) splitGatedDuplicates(ctx context.Context, st *iterationState, wave []PendingToolCall) ([]PendingToolCall, []gatedDuplicate) {
	if len(wave) < 2 {
		return wave, nil
	}
	var seen map[string]string
	var dups []gatedDuplicate
	var out []PendingToolCall
	for i, tc := range wave {
		if !sharesToolName(wave, i) {
			if dups != nil {
				out = append(out, tc)
			}
			continue
		}
		key := toolCacheKey(tc.Name, tc.ArgsJSON)
		leaderID, dup := seen[key]
		if dup && al.foldsDuplicate(ctx, st, tc) {
			if dups == nil {
				out = append(make([]PendingToolCall, 0, len(wave)), wave[:i]...)
			}
			dups = append(dups, gatedDuplicate{call: tc, leaderID: leaderID})
			continue
		}
		if seen == nil {
			seen = make(map[string]string, 2)
		}
		if !dup {
			seen[key] = tc.ID
		}
		if dups != nil {
			out = append(out, tc)
		}
	}
	if dups == nil {
		return wave, nil
	}
	return out, dups
}

// sharesToolName reports whether another call in wave uses wave[i]'s tool,
// so the common wave of distinct tools builds no argument keys.
func sharesToolName(wave []PendingToolCall, i int) bool {
	for j := range wave {
		if j != i && wave[j].Name == wave[i].Name {
			return true
		}
	}
	return false
}

// foldsDuplicate reports whether a repeat of tc reuses the first call's
// result: its tool always asks for confirmation, or the policy makes this
// call ask. The policy is consulted only for an actual repeat, and the
// verdict is kept for the gate, so a checker that records or counts sees
// each call once.
func (al *AgentLoop) foldsDuplicate(ctx context.Context, st *iterationState, tc PendingToolCall) bool {
	tool, ok := al.Tools.Get(tc.Name)
	if !ok {
		return false
	}
	if tool.Descriptor().RequiresConfirmation {
		return true
	}
	if al.Permissions == nil {
		return false
	}
	if st == nil {
		return al.Permissions.Check(ctx, tc.Name, tc.ArgsJSON) == PermissionConfirm
	}
	d := al.permissionFor(ctx, st, tc)
	st.cacheVerdict(tc.ID, tc.Name, tc.ArgsJSON, d)
	return d == PermissionConfirm
}

// copyDuplicateResults records each duplicate's reply as a copy of its
// leader's, so every ToolCallID still gets a matching tool message. A
// leader with no recorded result (wave aborted) is skipped and left to
// synthesizeMissingToolErrors. Runs after wg.Wait, so no goroutine writes
// concurrently.
func (ws *waveState) copyDuplicateResults(dups []gatedDuplicate) {
	for _, d := range dups {
		msg, ok := ws.toolMsgs[d.leaderID]
		if !ok {
			continue
		}
		msg.ToolCallID = d.call.ID
		_, isResult := ws.resultsByID[d.leaderID]
		ws.recordToolMsg(d.call.ID, msg, isResult)
	}
}

// permissionFor returns the policy verdict for tCall: Prompt without a
// checker, the verdict cached at speculation time when name and args
// still match, otherwise a fresh Check.
func (al *AgentLoop) permissionFor(ctx context.Context, st *iterationState, tCall PendingToolCall) PermissionDecision {
	if al.Permissions == nil {
		return PermissionPrompt
	}
	if d, ok := st.cachedVerdict(tCall.ID, tCall.Name, tCall.ArgsJSON); ok {
		return d
	}
	return al.Permissions.Check(ctx, tCall.Name, tCall.ArgsJSON)
}

// executeToolCall is the per-tool goroutine body. The caller spawns it
// with `go al.executeToolCall(...)`; every return path matches the
// original inline goroutine 1:1 — same lock acquisitions, same write
// targets, same emit ordering. Refactor cardinal rule: do not change
// behavior here.
func (al *AgentLoop) executeToolCall(ctx context.Context, st *iterationState, ws *waveState, tCall PendingToolCall) {
	st.specMu.Lock()
	sm, speculated := st.specMap[tCall.ID]
	st.specMu.Unlock()

	// One ID for the whole call, so whoever rules on it, runs it or records
	// it can tell it is the same one. A speculated call already runs under its.
	var callID string
	if speculated {
		callID = sm.callID
	} else {
		callID = newToolCallID()
	}
	tool, desc, ok := al.gateToolCall(tools.WithToolCallID(ctx, callID), st, ws, tCall)
	if !ok {
		return
	}

	var cacheKey string
	cacheOK := false
	_, answered := st.answers[tCall.approvalKey()] // an answer holds for this call only
	if al.Cache != nil && desc.Cacheable && !answered {
		cacheOK = true
		cacheKey = toolCacheKey(tCall.Name, tCall.ArgsJSON)
	}

	al.emit(ctx, st.sessionKey, st.streamChan, Event(ToolCallEvent{
		ID:       callID,
		Name:     tCall.Name,
		ArgsJSON: tCall.ArgsJSON,
		Reused:   speculated,
	}))

	if cacheOK {
		if cached, hit := al.Cache.Get(cacheKey); hit {
			al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Cache hit for %s, skipping execution.", tCall.Name)}))
			ws.recordToolMsg(tCall.ID, history.Message{Role: "tool", Content: cached, ToolCallID: tCall.ID, CorrelationID: callID}, true)
			return
		}
	}

	out := al.runToolBody(ctx, st, tool, tCall, callID, sm)
	content := out.text
	isToolErr := out.err != nil
	if isToolErr {
		content = al.formatToolError(ToolErrorContext{
			ToolName:  tCall.Name,
			ArgsJSON:  tCall.ArgsJSON,
			Iteration: st.iteration,
			Cause:     out.err,
		})
	}

	isInlineResult := false
	if !isToolErr && desc.Inline {
		isInlineResult = true
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ContentEvent{Text: "\n\n" + content + "\n\n", Inline: true}))
	}

	// Never cache a degraded result. Its text carries a partial-success
	// note naming artifacts that landed *this* run, and a cache hit
	// short-circuits before recordDegradation — so replaying it would
	// tell a later turn's model that work already exists while the host
	// sees a clean turn with no DegradedEvent.
	if cacheOK && !isToolErr && out.degraded == nil && !out.pending {
		al.Cache.Put(cacheKey, content)
	}

	ws.recordToolMsg(tCall.ID, history.Message{
		Role:           "tool",
		Content:        content,
		ToolCallID:     tCall.ID,
		CorrelationID:  callID,
		IsError:        isToolErr,
		IsInlineResult: isInlineResult,
		Pending:        out.pending && !isToolErr,
		Answered:       answered,
	}, !isToolErr)
}

// gateToolCall runs every check that may answer a call without executing
// it: the plan-mode gate, the registry lookup, the permission policy and
// HITL approval. It reports ok=false when the call was answered (a refusal
// result is recorded) or deferred; otherwise it returns the tool to run.
func (al *AgentLoop) gateToolCall(ctx context.Context, st *iterationState, ws *waveState, tCall PendingToolCall) (tools.Tool, tools.ToolDescriptor, bool) {
	// Plan-mode gate runs before the tool-registry lookup so
	// exit_plan_mode can be a loop-level sentinel even when the caller
	// did not register a concrete tool for it.
	// A call answered through ResumeWithResults runs nothing, so plan mode
	// lets it pass.
	_, answered := st.answers[tCall.approvalKey()]
	if (!answered || tCall.Name == ExitPlanModeToolName) && al.runPlanModeGate(ctx, st.sessionKey, st.streamChan, ws, tCall) {
		return nil, tools.ToolDescriptor{}, false
	}

	tool, ok := al.Tools.Get(tCall.Name)
	if !ok {
		// Observational, not terminal: the model reads the tool error and
		// the run carries on, so ErrorEvent (which ends a run) is wrong here.
		toolErr := &ToolNotFoundError{ToolName: tCall.Name}
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Model called unknown tool %q — answering with a tool error.", tCall.Name)}))
		ws.recordToolRefusal(tCall.ID, toolErr.Error())
		return nil, tools.ToolDescriptor{}, false
	}
	desc := tool.Descriptor()

	// Consult the permission policy before HITL. Allow bypasses
	// RequiresConfirmation; Deny short-circuits even for tools that
	// would otherwise run without a prompt; Prompt falls through to the
	// existing HITL flow.
	permDecision := al.permissionFor(ctx, st, tCall)
	if r, ok := policyRulings[permDecision]; ok {
		al.observeVerdict(ctx, tCall, r, false)
	}
	if permDecision == PermissionAllow && desc.RequiresConfirmation && !answered {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Permission policy auto-approved %s (bypassing HITL).", tCall.Name)}))
	}
	if permDecision == PermissionDeny {
		deniedErr := &PermissionDeniedError{ToolName: tCall.Name}
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Permission policy denied %s — skipping execution.", tCall.Name)}))
		ws.recordToolRefusal(tCall.ID, fmt.Sprintf("%v. This is a permission gate, not a tool failure — the policy denied the call deterministically; do not retry. Tell the user the requested action requires a permission they have not granted, and ask whether they have an alternative approach.", deniedErr))
		return nil, tools.ToolDescriptor{}, false
	}

	if answered {
		al.observeVerdict(ctx, tCall, RulingAnswered, true)
		return tool, desc, true
	}

	// PermissionConfirm escalates a tool that would otherwise run ungated;
	// RequiresConfirmation covers tools that always prompt. Allow bypasses
	// both.
	if (desc.RequiresConfirmation || permDecision == PermissionConfirm) && permDecision != PermissionAllow {
		outcome := al.resolveApproval(ctx, st, ws, tCall)
		if outcome == hitlDeferred {
			return nil, tools.ToolDescriptor{}, false
		}
		if outcome != hitlApproved {
			ws.recordToolRefusal(tCall.ID, al.hitlRefusal(outcome, tCall.Name))
			return nil, tools.ToolDescriptor{}, false
		}
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: "Human APPROVED tool execution."}))
	}
	return tool, desc, true
}

// hitlRefusal is the tool result the model reads when HITL approval did
// not come through, worded per cause so it does not report a timeout or a
// missing handler as a user refusal.
func (al *AgentLoop) hitlRefusal(outcome hitlOutcome, toolName string) string {
	switch outcome {
	case hitlUnconfigured:
		gateErr := &ConfirmationGateUnconfiguredError{ToolName: toolName}
		return fmt.Sprintf("%v. This is a host-side configuration bug, not a user denial — do not tell the user they refused. Tell them the tool needs operator approval that has not been wired up, and ask whether you should proceed with an alternative the tool gate does not cover.", gateErr)
	case hitlTimedOut:
		timeoutErr := &HITLTimedOutError{ToolName: toolName, Timeout: al.ConfirmHITLTimeout}
		return fmt.Sprintf("%v. The user did NOT refuse — the approval prompt expired before they could respond. Do not paraphrase this as a denial or seek a workaround. Tell the user the approval window closed and ask them to repeat the request when they are ready to confirm.", timeoutErr)
	default:
		deniedErr := &HITLDeniedError{ToolName: toolName}
		return fmt.Sprintf("%v. This is a permission gate, not a tool failure. If the user's task genuinely needs this tool, ask them explicitly to grant permission rather than silently using a workaround.", deniedErr)
	}
}

// toolOutcome is one call's result after the OnToolResult hook.
type toolOutcome struct {
	text       string
	structured any
	degraded   *tools.Degradation
	pending    bool
	err        error
}

// runToolBody obtains the call's result, awaiting the speculation sm when
// the drainer already started it, then applies OnToolResult and the
// degradation note.
func (al *AgentLoop) runToolBody(ctx context.Context, st *iterationState, tool tools.Tool, tCall PendingToolCall, callID string, sm *speculativeExec) toolOutcome {
	toolCtx := al.toolCallContext(ctx, st, tCall.Name, callID)
	var out toolOutcome
	if answer, ok := st.answers[tCall.approvalKey()]; ok {
		out.text = answer
	} else if sm != nil {
		// If the drainer speculatively started this call mid-stream, block
		// on its result rather than re-executing. The speculation is always
		// for the exact argsJSON we have now because shouldSpeculate refuses
		// to speculate anything that could later be rewritten.
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Reusing speculative result for %s.", tCall.Name)}))
		// Take ownership: this path files the degradation (below), so the
		// iteration's discardSpeculations must not report it again.
		st.takeSpeculation(tCall.ID)
		out.text, out.structured, out.degraded, out.err = awaitSpeculative(toolCtx, sm)
		forward := SubAgentEmitterFromContext(toolCtx)
		for _, ev := range sm.takeEvents() {
			forward(ev)
		}
		// A nil err means doneCh closed, so sm.pending is safe to read.
		out.pending = out.err == nil && sm.pending
	} else {
		res, err := executeTool(toolCtx, tool, tCall.Name, tCall.ArgsJSON)
		out.text, out.structured, out.degraded, out.pending, out.err = res.Text, res.Structured, res.Degraded, res.Pending, err
	}
	if al.OnToolResult != nil {
		rewritten, hookErr := al.OnToolResult(toolCtx, callID, tCall.Name, tCall.ArgsJSON, out.text, out.structured, out.err)
		// Hook semantics:
		//   success in → (rewritten, nil): result rewritten
		//   success in → (_, hookErr):     conversion to tool error
		//   error in   → (_, nil):         hook recovered the call (rewritten becomes result)
		//   error in   → (_, hookErr):     hook replaced the original error
		if hookErr != nil {
			out.err = hookErr
		} else {
			out.text, out.err = rewritten, nil
		}
	}
	out.text = applyDegradation(ctx, tCall.Name, out.text, out.degraded, out.err)
	return out
}

// toolCallContext carries what a running tool may use: progress and
// sub-agent event forwarding, dynamic context, HITL, pricing and the call's
// correlation ID. Forwarded sub-agent events block until the reader takes
// them (ctx.Done is the way out), so a slow reader never misses a worker's
// content or its done; tool progress stays non-blocking, as a dropped update
// is superseded by the next. EventHandlers see every event either way.
func (al *AgentLoop) toolCallContext(ctx context.Context, st *iterationState, toolName, callID string) context.Context {
	handle := func(ev StreamEvent) {
		for _, h := range al.EventHandlers {
			safeCallHandler(h, ctx, st.sessionKey, ev)
		}
	}
	forward := func(ev StreamEvent) {
		select {
		case st.streamChan <- ev:
		case <-ctx.Done():
		}
		handle(ev)
	}
	toolCtx := tools.WithProgressFunc(ctx, func(msg string) {
		ev := Event(ToolProgressEvent{Name: toolName, ToolCallID: callID, Message: msg})
		select {
		case st.streamChan <- ev:
		default:
		}
		handle(ev)
	})
	toolCtx = WithDynamicContextFunc(toolCtx, bindSessionKey(al.DynamicContext, st.sessionKey))
	toolCtx = WithConfirmHITL(toolCtx, al.ConfirmHITL)
	toolCtx = WithConfirmHITLTimeout(toolCtx, al.ConfirmHITLTimeout)
	if al.PriceTable != nil {
		toolCtx = context.WithValue(toolCtx, pricingKey{}, pricing{table: al.PriceTable, model: al.PriceModel})
	}
	toolCtx = tools.WithToolCallID(toolCtx, callID)
	return WithSubAgentEmitter(toolCtx, forward)
}

// recordToolRefusal answers a call that was not executed with an error
// result the model reads.
func (ws *waveState) recordToolRefusal(id, content string) {
	ws.recordToolMsg(id, history.Message{Role: "tool", Content: content, ToolCallID: id, IsError: true}, false)
}

// detectLoops feeds the wave's calls to the anti-loop detector in call order,
// once every call has returned, so the outcome never depends on goroutine
// scheduling. wave carries the model's own (unsubstituted) arguments, which
// is what loopDetectorFromHistory hashes too. Only results with a
// CorrelationID count: the calls that ran or hit the cache, never refusals,
// and not those whose result said the work is still pending (waiting).
// A warning is appended to the stored result; a kill keeps the tripping
// call's real result (it ran) and records the fatal error, which ends the
// wave loop. Runs on the loop goroutine after wg.Wait, so ws needs no lock.
func (al *AgentLoop) detectLoops(ctx context.Context, st *iterationState, ws *waveState, wave []PendingToolCall) {
	for _, tc := range wave {
		msg, ok := ws.toolMsgs[tc.ID]
		if !ok || msg.CorrelationID == "" || msg.Pending {
			continue
		}
		warn, err := st.tracker.AddAndDetect(tc.Name, tc.ArgsJSON, msg.Content, msg.Answered)
		if err != nil {
			ws.fatalErr = fmt.Errorf("%w: %w", ErrLoopDetected, err)
			return
		}
		if warn != "" {
			msg.Content += "\n\n" + warn
			ws.toolMsgs[tc.ID] = msg
			al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: "System inserted an anti-loop warning into context window."}))
		}
	}
}
