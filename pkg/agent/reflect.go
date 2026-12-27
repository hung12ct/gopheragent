package agent

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// defaultReflectPrompt is the critique instruction appended to the conversation
// at each self-critique round when ReflectPrompt is empty. It is intentionally
// domain-agnostic: it asks for a verbatim repeat on a correct answer so a
// no-change round produces identical output and the loop can detect
// convergence early.
const defaultReflectPrompt = "Review your previous answer against the user's original question. " +
	"If it is incomplete, incorrect, or can be materially improved, produce the revised answer and nothing else. " +
	"If the current answer is already correct, repeat it verbatim — no commentary, no preface, no mention of this review. " +
	"Output only the final answer text."

// runReflectRounds drives the configured self-critique passes and returns
// the answer to keep. msgs must already end with the assistant's current
// answer; the last message's Content and ProviderMeta are rewritten in
// place for each round so the next critique sees the answer it is
// reviewing, and restored when a round is rejected.
//
// Without a Scorer this is last-wins: any non-empty, textually different
// revision is adopted, which is what the loop has always done. With a
// Scorer it is best-wins: a revision must strictly beat the best score so
// far, so ties and regressions keep the earlier answer and a critique
// pass can no longer degrade the response.
func (al *AgentLoop) runReflectRounds(ctx context.Context, st *iterationState, msgs []history.Message, finalContent string) string {
	best := finalContent
	last := len(msgs) - 1
	bestMeta := msgs[last].ProviderMeta
	bestScore, haveBest := al.scoreCandidate(ctx, st, msgs, best, 0)

	for r := 1; r <= al.Reflect; r++ {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
			Message: fmt.Sprintf("Self-critique pass %d/%d...", r, al.Reflect),
		}))
		revised, meta, rerr := al.reflectOnce(ctx, st, msgs, r)
		if rerr != nil {
			al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
				Message: fmt.Sprintf("Self-critique aborted: %v", rerr),
			}))
			break
		}
		if revised == "" || revised == strings.TrimSpace(best) {
			continue
		}

		msgs[last].Content, msgs[last].ProviderMeta = revised, meta
		var adopted *float64
		if al.Scorer != nil {
			score, ok := al.scoreCandidate(ctx, st, msgs, revised, r)
			// An unranked revision cannot be shown to be an improvement,
			// so it loses to the incumbent the same way a lower-scoring
			// one does.
			if !ok || (haveBest && score <= bestScore) {
				msgs[last].Content, msgs[last].ProviderMeta = best, bestMeta
				al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
					Message: fmt.Sprintf("Self-critique pass %d discarded: %s.", r, rejectionDetail(score, ok, bestScore)),
				}))
				continue
			}
			bestScore, haveBest, adopted = score, true, &score
		}

		best, bestMeta = revised, meta
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ReflectedEvent{
			Text:  best,
			Round: r,
			Score: adopted,
		}))
	}
	return best
}

// scoreCandidate ranks one candidate answer. Reports ok=false when no
// Scorer is configured, the Scorer failed, or it returned NaN or ±Inf — a
// scorer error degrades the round to unranked rather than failing the
// turn, and a non-finite score cannot be ordered (every comparison with
// NaN is false, so it would win every later round).
func (al *AgentLoop) scoreCandidate(ctx context.Context, st *iterationState, msgs []history.Message, answer string, round int) (float64, bool) {
	if al.Scorer == nil {
		return 0, false
	}
	score, err := al.Scorer.Score(ctx, RunResult{Answer: answer, Messages: msgs, Round: round})
	if err == nil && (math.IsNaN(score) || math.IsInf(score, 0)) {
		err = fmt.Errorf("non-finite score %v", score)
	}
	if err != nil {
		al.emit(ctx, st.sessionKey, st.streamChan, Event(ThoughtEvent{
			Message: fmt.Sprintf("Scorer failed on round %d: %v", round, err),
		}))
		return 0, false
	}
	return score, true
}

// rejectionDetail renders why a round lost, for the thought event. A
// round only reaches here unranked or beaten by an existing best, so
// those are the only two cases.
func rejectionDetail(score float64, scored bool, best float64) string {
	if !scored {
		return "the scorer could not rank it"
	}
	return fmt.Sprintf("scored %.4g, not better than the kept %.4g", score, best)
}

// reflectOnce runs a single self-critique round. baseMsgs is the stored
// history ending with the assistant's current answer; the request is built
// from the iteration's own request (st.reqMsgs: windowed, compacted and
// pruned) plus that answer, through buildMsgsForLLM, so a critique round
// never sends more than the call it reviews. It offers the same tools as
// that call: the request prefix, tools included, stays byte-identical and
// keeps the prompt cache. A reply that calls a tool is no revision.
//
// The synthetic critique user message is NOT persisted; it lives only for the
// duration of this call so prompt cost scales linearly with rounds instead of
// ballooning the saved history.
//
// The call goes through retryLoop like the main call, so a transient
// failure is retried under RetryConfig until the round has streamed
// content. Content events emitted by the provider are forwarded to
// streamChan tagged with Source="reflect:<round>" so streaming UIs can
// render / filter critique passes distinctly from the canonical answer. The
// final accumulated text is returned to the caller with the provider's meta
// for it; the caller emits the canonical ReflectedEvent and decides whether
// to update history.
func (al *AgentLoop) reflectOnce(ctx context.Context, st *iterationState, baseMsgs []history.Message, round int) (string, []byte, error) {
	prompt := al.ReflectPrompt
	if prompt == "" {
		prompt = defaultReflectPrompt
	}
	a := &reflectAttempt{
		al:     al,
		st:     st,
		msgs:   al.critiqueRequest(ctx, st, baseMsgs, prompt),
		source: fmt.Sprintf("reflect:%d", round),
	}
	if err := al.retryLoop(ctx, st, a.source, a.call); err != nil {
		return "", nil, fmt.Errorf("agent: reflect round %d: %w", round, err)
	}
	if len(a.res.ToolCalls) > 0 {
		return "", nil, nil
	}
	return strings.TrimSpace(a.buf.String()), a.res.ProviderMeta, nil
}

// reflectAttempt carries one critique round across retry attempts. buf
// and emitted are written by forward and read only after it has finished.
type reflectAttempt struct {
	al      *AgentLoop
	st      *iterationState
	msgs    []history.Message
	source  string
	buf     strings.Builder
	emitted bool
	res     LLMResult
}

// call runs one provider attempt for the round and records its usage.
func (a *reflectAttempt) call(ctx context.Context) (bool, error) {
	a.buf.Reset()
	a.emitted = false
	if err := a.al.checkBeforeLLM(ctx, a.st.sessionKey, a.msgs); err != nil {
		return false, err
	}
	pChan := make(chan StreamEvent, 32)
	done := make(chan struct{})
	go a.forward(ctx, pChan, done)
	res, err := a.al.LLM.GenerateStream(a.al.llmCallContext(ctx, a.st), a.msgs, a.st.reqTools, pChan)
	close(pChan)
	<-done
	a.al.recordUsage(ctx, a.st.sessionKey, a.st.streamChan, a.al.PriceModel, res.Usage)
	a.res = res
	return a.emitted, err
}

// forward accumulates the round's content and forwards its events tagged
// with the round's source, until pChan closes or ctx is done.
func (a *reflectAttempt) forward(ctx context.Context, pChan <-chan StreamEvent, done chan<- struct{}) {
	defer close(done)
	for ev := range pChan {
		if p, ok := ev.Payload.(ContentEvent); ok {
			a.buf.WriteString(p.Text)
			a.emitted = true
		}
		// Don't forward usage/done from the nested call: the outer loop
		// owns the "done" lifecycle, and the round's usage is recorded
		// once from its LLMResult, like any other call.
		if ev.Type == EventTypeUsage || ev.Type == EventTypeDone {
			continue
		}
		tagged := ev
		if tagged.Source == "" {
			tagged.Source = a.source
		} else {
			tagged.Source = a.source + ">" + tagged.Source
		}
		select {
		case a.st.streamChan <- tagged:
			for _, h := range a.al.EventHandlers {
				safeCallHandler(h, ctx, a.st.sessionKey, tagged)
			}
		case <-ctx.Done():
			for range pChan {
			}
			return
		}
	}
}

// critiqueRequest builds one critique round's request: the iteration's
// request plus the current answer, augmented like any LLM call, then the
// critique prompt. Falls back to the stored history when no LLM call
// recorded a request (not reachable from the loop).
func (al *AgentLoop) critiqueRequest(ctx context.Context, st *iterationState, baseMsgs []history.Message, prompt string) []history.Message {
	if st.reqMsgs == nil {
		out := make([]history.Message, 0, len(baseMsgs)+1)
		out = append(out, baseMsgs...)
		return append(out, history.Message{Role: "user", Content: prompt})
	}
	req := make([]history.Message, 0, len(st.reqMsgs)+1)
	req = append(req, st.reqMsgs...)
	req = append(req, baseMsgs[len(baseMsgs)-1])
	req = al.buildMsgsForLLM(ctx, st.sessionKey, st.iteration, req)
	return append(req[:len(req):len(req)], history.Message{Role: "user", Content: prompt})
}
