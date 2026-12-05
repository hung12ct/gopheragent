package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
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
// may depend on it, and Resume runs them once the approval is answered.
func (al *AgentLoop) executeToolWaves(ctx context.Context, st *iterationState, ws *waveState, scheduled []PendingToolCall) {
	waves, schedErr := scheduleToolCalls(scheduled)
	if schedErr != nil {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
			Message: fmt.Sprintf("Tool scheduler: %v — running all calls in one wave.", schedErr),
		}))
		waves = [][]PendingToolCall{scheduled}
	}

	for i, wave := range waves {
		wave = ws.unfinished(wave)
		substitutedWave := substituteWaveArgs(ws, wave, func(toolName string, subErr error) {
			al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
				Message: fmt.Sprintf("Tool scheduler: substitution for %q failed: %v — skipping execution.", toolName, subErr),
			}))
		})

		dispatch, dups := al.splitGatedDuplicates(substitutedWave)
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
		al.detectLoops(ctx, st, ws, wave)

		if ws.fatalErr != nil || len(ws.pending) > 0 {
			break
		}
		if i < len(waves)-1 {
			al.checkpointWave(ctx, st, ws)
		}
	}
}

// checkpointWave saves the turn with the results recorded so far before the
// next wave runs, so a crash in a later wave does not lose work that already
// happened. The last wave is not checkpointed: recordToolTurn saves the whole
// turn right after. A failed checkpoint is reported as a thought and the
// waves go on: the assistant message is already on record, and the turn's
// final save reports a persistent failure. Saves per wave rather than per
// call because File and MySQL backends rewrite the whole session.
func (al *AgentLoop) checkpointWave(ctx context.Context, st *iterationState, ws *waveState) {
	if ws.base == nil {
		return
	}
	msgs := appendToolResultsInOrder(ws.base[:len(ws.base):len(ws.base)], ws.calls, ws.toolMsgs)
	if err := al.saveSession(ctx, st.sessionKey, msgs); err != nil {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Could not checkpoint tool results: %v", err)}))
	}
}

// gatedDuplicate is a confirmation-gated call that repeats an earlier call
// in the same wave with identical arguments; it reuses the leader's result.
type gatedDuplicate struct {
	call     PendingToolCall
	leaderID string
}

// splitGatedDuplicates removes calls to RequiresConfirmation tools that
// repeat an earlier call in the wave with the same name and canonical args.
// Models occasionally emit the same gated call twice in one turn; gating
// each one asks the user the same question twice and, once approved, runs
// the side effect twice. Ungated tools are left alone so read-only fan-out
// keeps its existing behavior.
func (al *AgentLoop) splitGatedDuplicates(wave []PendingToolCall) ([]PendingToolCall, []gatedDuplicate) {
	if len(wave) < 2 {
		return wave, nil
	}
	var seen map[string]string
	var dups []gatedDuplicate
	var out []PendingToolCall
	for i, tc := range wave {
		tool, ok := al.Tools.Get(tc.Name)
		if !ok || !tool.Descriptor().RequiresConfirmation {
			if dups != nil {
				out = append(out, tc)
			}
			continue
		}
		key := toolCacheKey(tc.Name, tc.ArgsJSON)
		if leaderID, dup := seen[key]; dup {
			if dups == nil {
				out = append(make([]PendingToolCall, 0, len(wave)), wave[:i]...)
			}
			dups = append(dups, gatedDuplicate{call: tc, leaderID: leaderID})
			continue
		}
		if seen == nil {
			seen = make(map[string]string, 2)
		}
		seen[key] = tc.ID
		if dups != nil {
			out = append(out, tc)
		}
	}
	if dups == nil {
		return wave, nil
	}
	return out, dups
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
	// Plan-mode gate runs before the tool-registry lookup so
	// exit_plan_mode can be a loop-level sentinel even when the caller
	// did not register a concrete tool for it.
	if al.runPlanModeGate(ctx, st.sessionKey, st.streamChan, ws, tCall) {
		return
	}

	tool, ok := al.Tools.Get(tCall.Name)
	if !ok {
		// Observational, not terminal: the model reads the tool error and
		// the run carries on, so ErrorEvent (which ends a run) is wrong here.
		toolErr := &ToolNotFoundError{ToolName: tCall.Name}
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Model called unknown tool %q — answering with a tool error.", tCall.Name)}))
		ws.recordToolMsg(tCall.ID, history.Message{
			Role:       "tool",
			Content:    toolErr.Error(),
			ToolCallID: tCall.ID,
			IsError:    true,
		}, false)
		return
	}
	desc := tool.Descriptor()

	// Consult the permission policy before HITL. Allow bypasses
	// RequiresConfirmation; Deny short-circuits even for tools that
	// would otherwise run without a prompt; Prompt falls through to the
	// existing HITL flow.
	permDecision := al.permissionFor(ctx, st, tCall)
	if permDecision == PermissionAllow && desc.RequiresConfirmation {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Permission policy auto-approved %s (bypassing HITL).", tCall.Name)}))
	}
	if permDecision == PermissionDeny {
		deniedErr := &PermissionDeniedError{ToolName: tCall.Name}
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Permission policy denied %s — skipping execution.", tCall.Name)}))
		ws.recordToolMsg(tCall.ID, history.Message{
			Role:       "tool",
			Content:    fmt.Sprintf("%v. This is a permission gate, not a tool failure — the policy denied the call deterministically; do not retry. Tell the user the requested action requires a permission they have not granted, and ask whether they have an alternative approach.", deniedErr),
			ToolCallID: tCall.ID,
			IsError:    true,
		}, false)
		return
	}

	// PermissionConfirm escalates a tool that would otherwise run ungated;
	// RequiresConfirmation covers tools that always prompt. Allow bypasses
	// both.
	if (desc.RequiresConfirmation || permDecision == PermissionConfirm) && permDecision != PermissionAllow {
		outcome := al.resolveApproval(ctx, st, ws, tCall)
		if outcome == hitlDeferred {
			return
		}
		if outcome != hitlApproved {
			var msg string
			switch outcome {
			case hitlUnconfigured:
				gateErr := &ConfirmationGateUnconfiguredError{ToolName: tCall.Name}
				msg = fmt.Sprintf("%v. This is a host-side configuration bug, not a user denial — do not tell the user they refused. Tell them the tool needs operator approval that has not been wired up, and ask whether you should proceed with an alternative the tool gate does not cover.", gateErr)
			case hitlTimedOut:
				timeoutErr := &HITLTimedOutError{ToolName: tCall.Name, Timeout: al.ConfirmHITLTimeout}
				msg = fmt.Sprintf("%v. The user did NOT refuse — the approval prompt expired before they could respond. Do not paraphrase this as a denial or seek a workaround. Tell the user the approval window closed and ask them to repeat the request when they are ready to confirm.", timeoutErr)
			default:
				deniedErr := &HITLDeniedError{ToolName: tCall.Name}
				msg = fmt.Sprintf("%v. This is a permission gate, not a tool failure. If the user's task genuinely needs this tool, ask them explicitly to grant permission rather than silently using a workaround.", deniedErr)
			}
			ws.recordToolMsg(tCall.ID, history.Message{
				Role:       "tool",
				Content:    msg,
				ToolCallID: tCall.ID,
				IsError:    true,
			}, false)
			return
		}
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: "Human APPROVED tool execution."}))
	}

	var cacheKey string
	cacheOK := false
	if al.Cache != nil && desc.Cacheable {
		cacheOK = true
		cacheKey = toolCacheKey(tCall.Name, tCall.ArgsJSON)
	}

	// Peek the speculative map before emitting so the tool_call event can
	// flag Reused=true at announcement time. The actual await/execute path
	// below uses the same (sm, speculated) values.
	st.specMu.Lock()
	sm, speculated := st.specMap[tCall.ID]
	st.specMu.Unlock()

	callID := newToolCallID()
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

	toolCtx := tools.WithProgressFunc(ctx, func(msg string) {
		ev := Event(ToolProgressEvent{
			Name:       tCall.Name,
			ToolCallID: callID,
			Message:    msg,
		})
		select {
		case st.streamChan <- ev:
			for _, h := range al.EventHandlers {
				safeCallHandler(h, ctx, st.sessionKey, ev)
			}
		default:
		}
	})
	toolCtx = WithDynamicContextFunc(toolCtx, al.DynamicContext)
	toolCtx = WithConfirmHITL(toolCtx, al.ConfirmHITL)
	toolCtx = WithConfirmHITLTimeout(toolCtx, al.ConfirmHITLTimeout)
	toolCtx = tools.WithToolCallID(toolCtx, callID)
	toolCtx = WithSubAgentEmitter(toolCtx, func(ev StreamEvent) {
		select {
		case st.streamChan <- ev:
			for _, h := range al.EventHandlers {
				safeCallHandler(h, ctx, st.sessionKey, ev)
			}
		default:
		}
	})
	// If the drainer speculatively started this call mid-stream, block
	// on its result rather than re-executing. The speculation is always
	// for the exact argsJSON we have now because shouldSpeculate refuses
	// to speculate anything that could later be rewritten.
	var toolResult string
	var structured any
	var execErr error
	var degraded *tools.Degradation
	if speculated {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: fmt.Sprintf("Reusing speculative result for %s.", tCall.Name)}))
		// Take ownership: this path files the degradation (below), so the
		// iteration's discardSpeculations must not report it again.
		st.takeSpeculation(tCall.ID)
		toolResult, structured, degraded, execErr = awaitSpeculative(toolCtx, sm)
	} else {
		res, err := executeTool(toolCtx, tool, tCall.Name, tCall.ArgsJSON)
		toolResult, structured, degraded, execErr = res.Text, res.Structured, res.Degraded, err
	}
	if al.OnToolResult != nil {
		rewritten, hookErr := al.OnToolResult(toolCtx, callID, tCall.Name, tCall.ArgsJSON, toolResult, structured, execErr)
		// Hook semantics:
		//   success in → (rewritten, nil): result rewritten
		//   success in → (_, hookErr):     conversion to tool error
		//   error in   → (_, nil):         hook recovered the call (rewritten becomes result)
		//   error in   → (_, hookErr):     hook replaced the original error
		if hookErr != nil {
			execErr = hookErr
		} else {
			toolResult = rewritten
			execErr = nil
		}
	}
	toolResult = applyDegradation(ctx, tCall.Name, toolResult, degraded, execErr)

	content := toolResult
	isToolErr := execErr != nil
	if isToolErr {
		content = al.formatToolError(ToolErrorContext{
			ToolName:  tCall.Name,
			ArgsJSON:  tCall.ArgsJSON,
			Iteration: st.iteration,
			Cause:     execErr,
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
	if cacheOK && !isToolErr && degraded == nil {
		al.Cache.Put(cacheKey, content)
	}

	ws.recordToolMsg(tCall.ID, history.Message{
		Role:           "tool",
		Content:        content,
		ToolCallID:     tCall.ID,
		CorrelationID:  callID,
		IsError:        isToolErr,
		IsInlineResult: isInlineResult,
	}, !isToolErr)
}

// detectLoops feeds the wave's calls to the anti-loop detector in call order,
// once every call has returned, so the outcome never depends on goroutine
// scheduling. wave carries the model's own (unsubstituted) arguments, which
// is what loopDetectorFromHistory hashes too. Only results with a
// CorrelationID count: the calls that ran or hit the cache, never refusals.
// A warning is appended to the stored result; a kill keeps the tripping
// call's real result (it ran) and records the fatal error, which ends the
// wave loop. Runs on the loop goroutine after wg.Wait, so ws needs no lock.
func (al *AgentLoop) detectLoops(ctx context.Context, st *iterationState, ws *waveState, wave []PendingToolCall) {
	for _, tc := range wave {
		msg, ok := ws.toolMsgs[tc.ID]
		if !ok || msg.CorrelationID == "" {
			continue
		}
		warn, err := st.tracker.AddAndDetect(tc.Name, tc.ArgsJSON, msg.Content)
		if err != nil {
			ws.fatalErr = err
			return
		}
		if warn != "" {
			msg.Content += "\n\n" + warn
			ws.toolMsgs[tc.ID] = msg
			al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{Message: "System inserted an anti-loop warning into context window."}))
		}
	}
}
