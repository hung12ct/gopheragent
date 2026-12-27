package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/cache"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// deferredLoop builds a DeferApprovals loop over sm whose ConfirmHITL fails
// the test: a deferred gate must never block on it.
func deferredLoop(t *testing.T, sm SessionManager, provider LLMProvider, toolList ...tools.Tool) *AgentLoop {
	t.Helper()
	reg := tools.NewRegistry()
	for _, tl := range toolList {
		reg.Register(tl)
	}
	loop := NewAgentLoop(sm, reg, provider)
	loop.DeferApprovals = true
	loop.ConfirmHITL = func(context.Context, string, string) bool {
		t.Error("ConfirmHITL called under DeferApprovals")
		return false
	}
	return loop
}

// drain collects a run's ActionRequiredEvent IDs and its terminal error.
func drain(seq iter.Seq[StreamEvent]) (ids []string, lastErr error) {
	for ev := range seq {
		switch p := ev.Payload.(type) {
		case ActionRequiredEvent:
			ids = append(ids, p.ID)
		case ErrorEvent:
			lastErr = p.Err
		}
	}
	return ids, lastErr
}

// keyed replaces the model's call IDs in given, which the tests script, with
// the approval IDs of the session's latest tool turn. Others stay as they are.
func keyed[T any](t *testing.T, loop *AgentLoop, given map[string]T) map[string]T {
	t.Helper()
	msgs, err := loop.Sessions.History(context.Background(), "s1")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	out := maps.Clone(given)
	if idx, _ := pendingToolTurn(msgs); idx >= 0 {
		for _, tc := range pendingCallsOf(msgs[idx]) {
			if v, ok := given[tc.ID]; ok {
				delete(out, tc.ID)
				out[tc.approvalKey()] = v
			}
		}
	}
	return out
}

// callOf returns the model's ID of the call that approvalID names.
func callOf(t *testing.T, loop *AgentLoop, approvalID string) string {
	t.Helper()
	msgs, err := loop.Sessions.History(context.Background(), "s1")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.ApprovalID == approvalID {
				return tc.ID
			}
		}
	}
	return "no call for " + approvalID
}

func toolTail(t *testing.T, sm *history.InMemSessionManager) []history.Message {
	t.Helper()
	msgs, err := sm.History(context.Background(), "s1")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	return msgs
}

func TestDeferApprovals_SuspendThenResumeAfterRestart(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	read := &sideEffectTool{name: "read"}
	first := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{{ToolCalls: []PendingToolCall{
		{ID: "c1", Name: "wipe", ArgsJSON: `{}`},
		{ID: "c2", Name: "read", ArgsJSON: `{}`},
	}}}}, wipe, read)

	ids, err := drain(first.RunText(context.Background(), "s1", "wipe it"))
	if !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("terminal error = %v, want ErrApprovalPending", err)
	}
	if len(ids) != 1 || callOf(t, first, ids[0]) != "c1" {
		t.Fatalf("ActionRequired IDs = %v, want [c1]", ids)
	}
	if wipe.runs.Load() != 0 || read.runs.Load() != 1 {
		t.Fatalf("runs wipe=%d read=%d, want 0 and 1", wipe.runs.Load(), read.runs.Load())
	}

	// A fresh loop over the same store stands in for a restarted process.
	second := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{{Content: "wiped"}}}, wipe, read)
	pending, err := second.PendingApprovals(context.Background(), "s1")
	if err != nil || len(pending) != 1 || pending[0].ID != ids[0] {
		t.Fatalf("PendingApprovals = %v, %v; want %v", pending, err, ids)
	}
	seq, err := second.Resume(context.Background(), "s1", keyed(t, second, map[string]bool{"c1": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := drain(seq); err != nil {
		t.Fatalf("resumed run error: %v", err)
	}
	if wipe.runs.Load() != 1 || read.runs.Load() != 1 {
		t.Fatalf("runs wipe=%d read=%d, want 1 and 1", wipe.runs.Load(), read.runs.Load())
	}

	msgs := toolTail(t, sm)
	n := len(msgs)
	if msgs[n-3].ToolCallID != "c1" || msgs[n-2].ToolCallID != "c2" || msgs[n-1].Content != "wiped" {
		t.Fatalf("tail = %+v, want c1 result, c2 result, final answer", msgs[n-3:])
	}
	if _, err := second.Resume(context.Background(), "s1", nil); !errors.Is(err, ErrNothingToResume) {
		t.Fatalf("second Resume error = %v, want ErrNothingToResume", err)
	}
}

func TestDeferApprovals_ResumeDenyAndUnknownID(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{{ID: "c1", Name: "wipe", ArgsJSON: `{}`}}},
		{Content: "ok, not wiping"},
	}}, wipe)
	if _, err := drain(loop.RunText(context.Background(), "s1", "wipe it")); !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("terminal error = %v, want ErrApprovalPending", err)
	}

	if _, err := loop.Resume(context.Background(), "s1", keyed(t, loop, map[string]bool{"nope": true})); !errors.Is(err, ErrUnknownApproval) {
		t.Fatalf("unknown ID error = %v, want ErrUnknownApproval", err)
	}
	seq, err := loop.Resume(context.Background(), "s1", keyed(t, loop, map[string]bool{"c1": false}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := drain(seq); err != nil {
		t.Fatalf("resumed run error: %v", err)
	}
	if wipe.runs.Load() != 0 {
		t.Fatalf("denied tool ran %d times", wipe.runs.Load())
	}
	msgs := toolTail(t, sm)
	reply := msgs[len(msgs)-2]
	if reply.ToolCallID != "c1" || !reply.IsError || !strings.Contains(reply.Content, "permission gate") {
		t.Fatalf("denial reply = %+v", reply)
	}
}

func TestDeferApprovals_DependentWaveWaitsForResume(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	read := &sideEffectTool{name: "read"}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "c1", Name: "wipe", ArgsJSON: `{}`},
			{ID: "c2", Name: "read", ArgsJSON: `{"after":"<output_of:c1>"}`},
		}},
		{Content: "done"},
	}}, wipe, read)
	if _, err := drain(loop.RunText(context.Background(), "s1", "go")); !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("terminal error = %v, want ErrApprovalPending", err)
	}
	if read.runs.Load() != 0 {
		t.Fatalf("dependent call ran before its input was approved")
	}
	// c2 is pending but ungated: a decision for it would be ignored, so it
	// must be rejected rather than let the call run "denied".
	if _, err := loop.Resume(context.Background(), "s1", keyed(t, loop, map[string]bool{"c2": false})); !errors.Is(err, ErrUnknownApproval) {
		t.Fatalf("decision for ungated call: err = %v, want ErrUnknownApproval", err)
	}

	seq, err := loop.Resume(context.Background(), "s1", keyed(t, loop, map[string]bool{"c1": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := drain(seq); err != nil {
		t.Fatalf("resumed run error: %v", err)
	}
	msgs := toolTail(t, sm)
	c2 := msgs[len(msgs)-2]
	if c2.ToolCallID != "c2" || !strings.Contains(c2.Content, `ran:{}`) {
		t.Fatalf("c2 reply = %+v, want args substituted from c1", c2)
	}
}

func TestDeferApprovals_PartialDecisionsSuspendAgain(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "c1", Name: "wipe", ArgsJSON: `{"k":1}`},
			{ID: "c2", Name: "wipe", ArgsJSON: `{"k":2}`},
		}},
	}}, wipe)
	if ids, err := drain(loop.RunText(context.Background(), "s1", "go")); !errors.Is(err, ErrApprovalPending) || len(ids) != 2 {
		t.Fatalf("first run: ids=%v err=%v", ids, err)
	}

	seq, err := loop.Resume(context.Background(), "s1", keyed(t, loop, map[string]bool{"c1": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	ids, err := drain(seq)
	if !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || callOf(t, loop, ids[0]) != "c2" {
		t.Fatalf("partial resume: ids=%v err=%v, want [c2] and ErrApprovalPending", ids, err)
	}
	if wipe.runs.Load() != 1 {
		t.Fatalf("wipe ran %d times, want 1", wipe.runs.Load())
	}
	pending, _ := loop.PendingApprovals(context.Background(), "s1")
	if len(pending) != 1 || callOf(t, loop, pending[0].ID) != "c2" {
		t.Fatalf("PendingApprovals = %v, want [c2]", pending)
	}
}

// A provider's opaque per-call state has to survive the trip into history
// and back out of it, or the provider cannot replay the call.
func TestToolCallProviderMetaSurvivesHistoryRoundTrip(t *testing.T) {
	calls := []PendingToolCall{
		{ID: "a", Name: "search", ArgsJSON: `{}`, ProviderMeta: []byte("sig-1")},
		{ID: "b", Name: "fetch", ArgsJSON: `{}`},
	}
	msgs := appendAssistantToolCallMsg(nil, "", calls, []byte(`{"turn":1}`))
	if string(msgs[0].ProviderMeta) != `{"turn":1}` {
		t.Fatalf("turn-level ProviderMeta not stored on the message: %q", msgs[0].ProviderMeta)
	}
	raw, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var stored history.Message
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	back := pendingCallsOf(stored)
	if string(back[0].ProviderMeta) != "sig-1" || back[1].ProviderMeta != nil {
		t.Fatalf("ProviderMeta lost in the round trip: %q / %q", back[0].ProviderMeta, back[1].ProviderMeta)
	}
	if strings.Contains(string(raw), `"provider_meta":null`) {
		t.Fatalf("an empty ProviderMeta must be omitted from stored JSON: %s", raw)
	}
}

// A policy that gates on an argument only a reference brings in must see the
// resolved argument both when it parks the call and when it is answered.
func TestDeferApprovals_CallGatedByAResolvedReference(t *testing.T) {
	ctx := context.Background()
	sm := history.NewInMemSessionManager("sys")
	find := &pathTool{}
	write := &sideEffectTool{name: "write"}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "c1", Name: "find", ArgsJSON: `{}`},
			{ID: "c2", Name: "write", ArgsJSON: `{"path":"<output_of:c1>"}`},
			{ID: "c3", Name: "write", ArgsJSON: `{"path":"/etc/<output_of:c2>"}`},
		}},
		{Content: "done"},
	}}, find, write)
	rules := &PermissionRuleSet{}
	if err := rules.AddConfirm(`write(*/etc/*)`); err != nil {
		t.Fatal(err)
	}
	loop.Permissions = rules
	if _, err := drain(loop.RunText(ctx, "s1", "go")); !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("terminal error = %v, want ErrApprovalPending", err)
	}

	// c3 matches the rule too, but nobody can judge it before c2 has run.
	pending, err := loop.PendingApprovals(ctx, "s1")
	if err != nil || len(pending) != 1 || callOf(t, loop, pending[0].ID) != "c2" || pending[0].ArgsJSON != `{"path":"/etc/passwd"}` {
		t.Fatalf("PendingApprovals = %+v, %v; want c2 with its resolved path", pending, err)
	}
	seq, err := loop.Resume(ctx, "s1", keyed(t, loop, map[string]bool{"c2": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if ids, err := drain(seq); !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || callOf(t, loop, ids[0]) != "c3" {
		t.Fatalf("after c2: ids=%v err=%v, want c3 to ask now", ids, err)
	}
	if write.runs.Load() != 1 {
		t.Fatalf("write ran %d times, want 1", write.runs.Load())
	}
}

type pathTool struct{}

func (*pathTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{Name: "find", Description: "finds a path"}
}

func (*pathTool) Execute(context.Context, string) (tools.Result, error) {
	return tools.Text("/etc/passwd"), nil
}

// argRecorder returns out and keeps the arguments it ran with.
type argRecorder struct {
	name, out string
	confirm   bool
	args      []string
}

func (r *argRecorder) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{Name: r.name, Description: "records", RequiresConfirmation: r.confirm}
}

func (r *argRecorder) Execute(_ context.Context, args string) (tools.Result, error) {
	r.args = append(r.args, args)
	return tools.Text(r.out), nil
}

// A call whose reference resolves to the arguments of another gated call
// runs in a later wave, so it is a question of its own: both IDs stay valid.
func TestDeferApprovals_DuplicateAcrossWavesStaysResumable(t *testing.T) {
	ctx := context.Background()
	sm := history.NewInMemSessionManager("sys")
	find, write := &argRecorder{name: "find", out: "x"}, &argRecorder{name: "write", out: "ok", confirm: true}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "b", Name: "write", ArgsJSON: `{"p":"<output_of:c>"}`},
			{ID: "a", Name: "write", ArgsJSON: `{"p":"x"}`},
			{ID: "c", Name: "find", ArgsJSON: `{}`},
		}},
		{Content: "done"},
	}}, find, write)
	ids, err := drain(loop.RunText(ctx, "s1", "go"))
	if !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || callOf(t, loop, ids[0]) != "a" {
		t.Fatalf("run asked for %v, err=%v; want [a]", ids, err)
	}
	pending, err := loop.PendingApprovals(ctx, "s1")
	if err != nil || len(pending) != 2 {
		t.Fatalf("PendingApprovals = %+v, %v; want a and b", pending, err)
	}
	seq, err := loop.Resume(ctx, "s1", keyed(t, loop, map[string]bool{"a": true, "b": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := drain(seq); err != nil || len(write.args) != 2 {
		t.Fatalf("err=%v writes=%v, want both approved calls to run", err, write.args)
	}
}

// The anti-loop warning stored with a result must not change the arguments a
// human approved.
func TestDeferApprovals_ResumeRunsTheApprovedArguments(t *testing.T) {
	ctx := context.Background()
	sm := history.NewInMemSessionManager("sys")
	find, write := &argRecorder{name: "find", out: `{"id":"abc"}`}, &argRecorder{name: "write", out: "ok", confirm: true}
	call := func(id string) PendingToolCall { return PendingToolCall{ID: id, Name: "find", ArgsJSON: `{}`} }
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{call("f1")}},
		{ToolCalls: []PendingToolCall{call("f2")}},
		{ToolCalls: []PendingToolCall{call("f3"), {ID: "w", Name: "write", ArgsJSON: `{"id":"<output_of:f3.id>"}`}}},
		{Content: "done"},
	}}, find, write)
	var shown string
	for ev := range loop.RunText(ctx, "s1", "go") {
		if p, ok := ev.Payload.(ActionRequiredEvent); ok {
			shown = p.Args
		}
	}
	seq, err := loop.Resume(ctx, "s1", keyed(t, loop, map[string]bool{"w": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := drain(seq); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	if shown != `{"id":"abc"}` || len(write.args) != 1 || write.args[0] != shown {
		t.Fatalf("approved %s, executed %v", shown, write.args)
	}
}

func TestResumeWithResults_AnswerBecomesTheToolResult(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	ask := &sideEffectTool{name: "ask_user", confirm: true}
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	read := &argRecorder{name: "lookup"}
	provider := &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "c1", Name: "ask_user", ArgsJSON: `{}`},
			{ID: "c2", Name: "wipe", ArgsJSON: `{}`},
			{ID: "c3", Name: "lookup", ArgsJSON: `{"path":"<output_of:c1>"}`},
		}},
		{Content: "done"},
	}}
	loop := deferredLoop(t, sm, provider, ask, wipe, read)
	var mu sync.Mutex
	var verdicts []Verdict
	loop.VerdictHooks = append(loop.VerdictHooks, func(_ context.Context, v Verdict) {
		mu.Lock()
		defer mu.Unlock()
		verdicts = append(verdicts, v)
	})
	ctx := context.Background()
	if _, err := drain(loop.RunText(ctx, "s1", "ship it")); !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("terminal error = %v, want ErrApprovalPending", err)
	}

	if _, err := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{"nope": "x"})); !errors.Is(err, ErrUnknownApproval) {
		t.Fatalf("unknown ID error = %v, want ErrUnknownApproval", err)
	}
	// Answering one call leaves the other waiting, without asking the model.
	seq, err := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{"c1": "12 Lê Lợi"}))
	if err != nil {
		t.Fatalf("ResumeWithResults: %v", err)
	}
	ids, err := drain(seq)
	if !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || callOf(t, loop, ids[0]) != "c2" {
		t.Fatalf("ids = %v, err = %v; want c2 still pending", ids, err)
	}
	seq, err = loop.Resume(ctx, "s1", keyed(t, loop, map[string]bool{"c2": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := drain(seq); err != nil {
		t.Fatalf("resumed run error: %v", err)
	}

	if ask.runs.Load() != 0 || wipe.runs.Load() != 1 {
		t.Fatalf("runs ask=%d wipe=%d, want 0 and 1", ask.runs.Load(), wipe.runs.Load())
	}
	msgs := toolTail(t, sm)
	n := len(msgs)
	if got := msgs[n-4]; got.ToolCallID != "c1" || got.Content != "12 Lê Lợi" || got.IsError {
		t.Fatalf("answer = %+v", got)
	}
	if len(read.args) != 1 || !strings.Contains(read.args[0], "12 Lê Lợi") {
		t.Fatalf("dependent call args = %q, want the answer substituted", read.args)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(verdicts) != 2 || verdicts[0].Ruling != RulingAnswered || !verdicts[0].Resumed || verdicts[1].Ruling != RulingApproved {
		t.Fatalf("verdicts = %+v, want answered then approved", verdicts)
	}
}

func TestResumeWithResults_PolicyAndCache(t *testing.T) {
	run := func(t *testing.T, store *cache.SearchCache, policy PermissionChecker) ([]history.Message, *sideEffectTool, error) {
		sm := history.NewInMemSessionManager("sys")
		ask := &sideEffectTool{name: "ask_user", confirm: true}
		loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
			{ToolCalls: []PendingToolCall{{ID: "c1", Name: "ask_user", ArgsJSON: `{}`}}},
			{Content: "done"},
		}}, cacheableTool{ask})
		loop.Cache = store
		if _, err := drain(loop.RunText(context.Background(), "s1", "go")); !errors.Is(err, ErrApprovalPending) {
			t.Fatalf("terminal error = %v, want ErrApprovalPending", err)
		}
		loop.Permissions = policy
		seq, err := loop.ResumeWithResults(context.Background(), "s1", keyed(t, loop, map[string]string{"c1": ""}))
		if err == nil {
			_, err = drain(seq)
		}
		return toolTail(t, sm), ask, err
	}
	t.Run("an empty answer counts and is not cached", func(t *testing.T) {
		store := cache.NewSearchCache(10, time.Minute)
		msgs, ask, err := run(t, store, nil)
		if _, hit := store.Get(toolCacheKey("ask_user", `{}`)); err != nil || ask.runs.Load() != 0 || hit {
			t.Fatalf("err=%v runs=%d cached=%v, want none", err, ask.runs.Load(), hit)
		}
		if got := msgs[len(msgs)-2]; got.ToolCallID != "c1" || got.IsError {
			t.Fatalf("answer = %+v", got)
		}
	})
	t.Run("a policy that denies the tool refuses the answer", func(t *testing.T) {
		_, _, err := run(t, nil, denyAll{})
		if !errors.Is(err, ErrUnknownApproval) {
			t.Fatalf("err = %v, want ErrUnknownApproval", err)
		}
	})
}

type cacheableTool struct{ *sideEffectTool }

func (c cacheableTool) Descriptor() tools.ToolDescriptor {
	d := c.sideEffectTool.Descriptor()
	d.Cacheable = true
	return d
}

type denyAll struct{}

func (denyAll) Check(context.Context, string, string) PermissionDecision { return PermissionDeny }

// askTurn is a model turn that asks one question.
func askTurn(id, args string) LLMResult {
	return LLMResult{ToolCalls: []PendingToolCall{{ID: id, Name: "ask_user", ArgsJSON: args}}}
}

func contentOf(msgs []history.Message, callID string) string {
	for _, m := range msgs {
		if m.ToolCallID == callID {
			return m.Content
		}
	}
	return ""
}

// An answer is kept even though its call sits in a wave behind an approval
// that is still open.
func TestResumeWithResults_LaterWaveAnswerIsKept(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	ask := &sideEffectTool{name: "ask_user", confirm: true}
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	after := &argRecorder{name: "after"}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "c0", Name: "lookup", ArgsJSON: `{}`},
			{ID: "c1", Name: "wipe", ArgsJSON: `{}`},
			{ID: "c2", Name: "ask_user", ArgsJSON: `{"q":"<output_of:c0>"}`},
			{ID: "c3", Name: "after", ArgsJSON: `{"in":"<output_of:c2>"}`},
			{ID: "c4", Name: "ask_user", ArgsJSON: `{"q": "<output_of:c0>"}`}, // repeats c2
		}},
		{Content: "done"},
	}}, ask, wipe, after, &argRecorder{name: "lookup", out: "x"})
	ctx := context.Background()
	if _, err := drain(loop.RunText(ctx, "s1", "go")); !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("terminal error = %v, want ErrApprovalPending", err)
	}
	seq, err := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{"c2": "ANSWER"}))
	if err != nil {
		t.Fatalf("ResumeWithResults: %v", err)
	}
	if ids, err := drain(seq); !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || callOf(t, loop, ids[0]) != "c1" {
		t.Fatalf("ids = %v, err = %v; want only c1 pending", ids, err)
	}
	if got := contentOf(toolTail(t, sm), "c2"); got != "ANSWER" {
		t.Fatalf("stored answer = %q", got)
	}
	if got := contentOf(toolTail(t, sm), "c4"); got != "ANSWER" {
		t.Fatalf("the repeated question got %q, want the same answer", got)
	}
	if len(after.args) != 0 {
		t.Fatalf("a call behind the open approval ran: %q", after.args)
	}
	seq, err = loop.Resume(ctx, "s1", keyed(t, loop, map[string]bool{"c1": true}))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if ids, err := drain(seq); err != nil || len(ids) != 0 {
		t.Fatalf("ids = %v, err = %v; want a finished run", ids, err)
	}
	if ask.runs.Load() != 0 || wipe.runs.Load() != 1 || len(after.args) != 1 {
		t.Fatalf("runs ask=%d wipe=%d after=%d, want 0, 1, 1", ask.runs.Load(), wipe.runs.Load(), len(after.args))
	}
}

// A person who says "yes" to one question after another is not a stuck agent.
func TestResumeWithResults_EqualAnswersAreNotALoop(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	const n = 8
	var turns []LLMResult
	for i := range n {
		turns = append(turns, askTurn(fmt.Sprintf("c%d", i), fmt.Sprintf(`{"q":"question %d"}`, i)))
	}
	loop := deferredLoop(t, sm, &scriptProvider{turns: append(turns, LLMResult{Content: "done"})}, &sideEffectTool{name: "ask_user", confirm: true})
	ctx := context.Background()
	_, err := drain(loop.RunText(ctx, "s1", "go"))
	for i := range n {
		if !errors.Is(err, ErrApprovalPending) {
			t.Fatalf("before answer %d: err = %v, want ErrApprovalPending", i, err)
		}
		seq, rerr := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{fmt.Sprintf("c%d", i): "yes"}))
		if rerr != nil {
			t.Fatalf("answer %d: %v", i, rerr)
		}
		_, err = drain(seq)
	}
	if err != nil {
		t.Fatalf("last run error: %v", err)
	}
	for i := range n {
		if got := contentOf(toolTail(t, sm), fmt.Sprintf("c%d", i)); got != "yes" {
			t.Fatalf("answer %d stored as %q", i, got)
		}
	}
}

// A second delivery of one answer must not land on the next question, even
// when the provider repeats the call ID.
func TestResume_StaleAnswerIsRefused(t *testing.T) {
	for name, nextID := range map[string]string{"repeated ID": "c1", "new ID": "c2"} {
		t.Run(name, func(t *testing.T) {
			sm := history.NewInMemSessionManager("sys")
			loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
				askTurn("c1", `{"q":"city?"}`), askTurn(nextID, `{"q":"delete all?"}`), {Content: "done"},
			}}, &sideEffectTool{name: "ask_user", confirm: true})
			ctx := context.Background()
			_, _ = drain(loop.RunText(ctx, "s1", "go"))
			first, err1 := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{"c1": "Hanoi"}))
			second, err2 := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{"c1": "Hanoi"}))
			approve, err3 := loop.Resume(ctx, "s1", keyed(t, loop, map[string]bool{"c1": true}))
			if err := errors.Join(err1, err2, err3); err != nil {
				t.Fatal(err)
			}
			if _, err := drain(first); !errors.Is(err, ErrApprovalPending) {
				t.Fatalf("first: %v, want the next question", err)
			}
			before := len(toolTail(t, sm))
			if _, err := drain(second); !errors.Is(err, ErrUnknownApproval) {
				t.Fatalf("second: %v, want ErrUnknownApproval", err)
			}
			if _, err := drain(approve); !errors.Is(err, ErrUnknownApproval) {
				t.Fatalf("stale approval: %v, want ErrUnknownApproval", err)
			}
			if after := len(toolTail(t, sm)); after != before {
				t.Fatalf("history grew from %d to %d messages", before, after)
			}
		})
	}
}

// Plan mode or a policy that starts to allow the tool, both set after the
// question was asked, neither lose the answer nor leave it out of the audit.
func TestResumeWithResults_AnswerSurvivesModeChanges(t *testing.T) {
	for name, change := range map[string]func(*AgentLoop){
		"plan mode":    func(al *AgentLoop) { al.SetPlanMode("s1", true) },
		"policy allow": func(al *AgentLoop) { al.Permissions = allowAll{} },
	} {
		t.Run(name, func(t *testing.T) {
			sm := history.NewInMemSessionManager("sys")
			ask := &sideEffectTool{name: "ask_user", confirm: true}
			loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{askTurn("c1", `{}`), {Content: "done"}}}, ask)
			var last Ruling
			loop.VerdictHooks = append(loop.VerdictHooks, func(_ context.Context, v Verdict) { last = v.Ruling })
			ctx := context.Background()
			_, _ = drain(loop.RunText(ctx, "s1", "go"))
			seq, err := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{"c1": "ANSWER"}))
			if err != nil {
				t.Fatal(err)
			}
			change(loop)
			if _, err := drain(seq); err != nil {
				t.Fatalf("run error: %v", err)
			}
			if got := contentOf(toolTail(t, sm), "c1"); got != "ANSWER" || ask.runs.Load() != 0 || last != RulingAnswered {
				t.Fatalf("content=%q runs=%d ruling=%q", got, ask.runs.Load(), last)
			}
		})
	}
}

type allowAll struct{}

func (allowAll) Check(context.Context, string, string) PermissionDecision { return PermissionAllow }

// Repeats are matched the way PendingApprovals folds them: after references
// are resolved.
func TestResumeWithResults_RepeatThroughAnotherReference(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{
			{ID: "a", Name: "first", ArgsJSON: `{}`},
			{ID: "b", Name: "second", ArgsJSON: `{}`},
			{ID: "w", Name: "wipe", ArgsJSON: `{}`},
			{ID: "c1", Name: "ask_user", ArgsJSON: `{"q":"<output_of:a>"}`},
			{ID: "c2", Name: "ask_user", ArgsJSON: `{"q":"<output_of:b>"}`},
			{ID: "c3", Name: "ask_user", ArgsJSON: `{"q":"<output_of:w>"}`},
		}},
	}}, &argRecorder{name: "first", out: "x"}, &argRecorder{name: "second", out: "x"},
		&sideEffectTool{name: "wipe", confirm: true}, &sideEffectTool{name: "ask_user", confirm: true})
	ctx := context.Background()
	_, _ = drain(loop.RunText(ctx, "s1", "go"))
	seq, err := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{"c1": "ANS"}))
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := drain(seq); !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || callOf(t, loop, ids[0]) != "w" {
		t.Fatalf("ids = %v, err = %v; want only w pending", ids, err)
	}
	msgs := toolTail(t, sm)
	if contentOf(msgs, "c1") != "ANS" || contentOf(msgs, "c2") != "ANS" {
		t.Fatalf("answers = %q, %q; want both ANS", contentOf(msgs, "c1"), contentOf(msgs, "c2"))
	}
	if got := contentOf(msgs, "c3"); got != "" {
		t.Fatalf("a call behind the open approval was closed with %q", got)
	}
}

// The caller may reuse its map as soon as the method returns.
func TestResume_KeepsItsOwnCopyOfTheMap(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{
		askTurn("c1", `{}`),
		{ToolCalls: []PendingToolCall{{ID: "c2", Name: "wipe", ArgsJSON: `{}`}}},
		{Content: "done"},
	}}, wipe, &sideEffectTool{name: "ask_user", confirm: true})
	ctx := context.Background()
	_, _ = drain(loop.RunText(ctx, "s1", "go"))
	answers := keyed(t, loop, map[string]string{"c1": "ANS"})
	seq, err := loop.ResumeWithResults(ctx, "s1", answers)
	if err != nil {
		t.Fatal(err)
	}
	clear(answers)
	ids, _ := drain(seq)
	if len(ids) != 1 || callOf(t, loop, ids[0]) != "c2" || contentOf(toolTail(t, sm), "c1") != "ANS" {
		t.Fatalf("ids = %v, answer = %q", ids, contentOf(toolTail(t, sm), "c1"))
	}
	decisions := map[string]bool{ids[0]: false}
	seq, err = loop.Resume(ctx, "s1", decisions)
	if err != nil {
		t.Fatal(err)
	}
	decisions[ids[0]] = true
	if _, err := drain(seq); err != nil || wipe.runs.Load() != 0 {
		t.Fatalf("err = %v, runs = %d; a denied call must not run", err, wipe.runs.Load())
	}
}

// "Anything else?" may be asked again and again while the answers differ; the
// same question with the same answer is still a loop.
func TestResumeWithResults_SameQuestion(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(i int) string
		loops  bool
	}{
		"new answers": {func(i int) string { return fmt.Sprintf("item %d", i) }, false},
		"same answer": {func(int) string { return "no" }, true},
	} {
		t.Run(name, func(t *testing.T) {
			const n = 7
			var turns []LLMResult
			for i := range n {
				turns = append(turns, askTurn(fmt.Sprintf("c%d", i), `{"q":"anything else?"}`))
			}
			loop := deferredLoop(t, history.NewInMemSessionManager("sys"), &scriptProvider{turns: append(turns, LLMResult{Content: "done"})},
				&sideEffectTool{name: "ask_user", confirm: true})
			ctx := context.Background()
			_, err := drain(loop.RunText(ctx, "s1", "go"))
			for i := 0; i < n && errors.Is(err, ErrApprovalPending); i++ {
				seq, rerr := loop.ResumeWithResults(ctx, "s1", keyed(t, loop, map[string]string{fmt.Sprintf("c%d", i): tc.answer(i)}))
				if rerr != nil {
					t.Fatalf("answer %d: %v", i, rerr)
				}
				_, err = drain(seq)
			}
			if errors.Is(err, ErrLoopDetected) != tc.loops || (!tc.loops && err != nil) {
				t.Fatalf("err = %v, want loop = %v", err, tc.loops)
			}
		})
	}
}

// A provider that repeats call IDs must not let a late second delivery of an
// approval run the next turn's call.
func TestResume_LateRepeatIsRefused(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	call := func(args string) LLMResult {
		return LLMResult{ToolCalls: []PendingToolCall{{ID: "wipe", Name: "wipe", ArgsJSON: args}}}
	}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{call(`{"path":"tmp"}`), call(`{"path":"home"}`), {Content: "done"}}}, wipe)
	ctx := context.Background()
	first, _ := drain(loop.RunText(ctx, "s1", "go"))
	if len(first) != 1 {
		t.Fatalf("ids = %v, want one", first)
	}
	seq, err := loop.Resume(ctx, "s1", map[string]bool{first[0]: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := drain(seq)
	if !errors.Is(err, ErrApprovalPending) || len(second) != 1 || second[0] == first[0] {
		t.Fatalf("ids = %v after %v, err = %v; want a new ID", second, first, err)
	}
	for _, stale := range []string{first[0], "wipe"} {
		if _, err := loop.Resume(ctx, "s1", map[string]bool{stale: true}); !errors.Is(err, ErrUnknownApproval) {
			t.Fatalf("Resume(%q) = %v, want ErrUnknownApproval", stale, err)
		}
	}
	if n := wipe.runs.Load(); n != 1 {
		t.Fatalf("wipe ran %d times, want 1", n)
	}
	pending, err := loop.PendingApprovals(ctx, "s1")
	if err != nil || len(pending) != 1 || pending[0].ID != second[0] {
		t.Fatalf("PendingApprovals = %+v, %v; want ID %s", pending, err, second[0])
	}
}

// The approval ID has to survive a restart: without it the call would fall
// back to the model's ID.
func TestResume_ApprovalIDSurvivesARestart(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	var log verdictLog
	start := func(turn LLMResult) *AgentLoop {
		sm, err := history.NewFileSessionManager(dir, "sys")
		if err != nil {
			t.Fatal(err)
		}
		loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{turn}}, wipe)
		WithVerdictHook(log.hook)(loop)
		return loop
	}
	ids, _ := drain(start(LLMResult{ToolCalls: []PendingToolCall{{ID: "wipe", Name: "wipe", ArgsJSON: `{}`}}}).RunText(ctx, "s1", "go"))
	if len(ids) != 1 || ids[0] == "wipe" {
		t.Fatalf("ids = %v, want one approval ID", ids)
	}

	loop := start(LLMResult{Content: "done"})
	if _, err := loop.Resume(ctx, "s1", map[string]bool{"wipe": true}); !errors.Is(err, ErrUnknownApproval) {
		t.Fatalf("Resume by the model's ID = %v, want ErrUnknownApproval", err)
	}
	seq, err := loop.Resume(ctx, "s1", map[string]bool{ids[0]: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drain(seq); err != nil || wipe.runs.Load() != 1 {
		t.Fatalf("err = %v, runs = %d", err, wipe.runs.Load())
	}
	if len(log.seen) == 0 {
		t.Fatal("no verdicts")
	}
	for _, v := range log.seen {
		if v.PendingID != ids[0] {
			t.Errorf("verdict %s has PendingID %q, want %q", v.Ruling, v.PendingID, ids[0])
		}
	}
}

// Turns saved before approval IDs existed are answered by the model's ID.
func TestResume_TurnWithoutApprovalIDs(t *testing.T) {
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{{Content: "done"}}}, wipe)
	ctx := context.Background()
	if err := sm.SaveHistory(ctx, "s1", []history.Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "wipe", Arguments: `{}`}}},
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := loop.PendingApprovals(ctx, "s1")
	if err != nil || len(pending) != 1 || pending[0].ID != "c1" {
		t.Fatalf("PendingApprovals = %+v, %v", pending, err)
	}
	seq, err := loop.Resume(ctx, "s1", map[string]bool{"c1": true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drain(seq); err != nil || wipe.runs.Load() != 1 {
		t.Fatalf("err = %v, runs = %d", err, wipe.runs.Load())
	}
}

// A loop with nobody to ask still names the call by its approval ID.
func TestResume_LoopWithoutCallbackReportsTheApprovalID(t *testing.T) {
	ctx := context.Background()
	sm := history.NewInMemSessionManager("sys")
	wipe := &sideEffectTool{name: "wipe", confirm: true}
	first, _ := drain(deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{askTurn("c1", `{}`)}}, &sideEffectTool{name: "ask_user", confirm: true}, wipe).RunText(ctx, "s1", "go"))
	loop := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{{Content: "done"}}}, &sideEffectTool{name: "ask_user", confirm: true}, wipe)
	loop.DeferApprovals, loop.ConfirmHITL = false, nil
	seq, err := loop.Resume(ctx, "s1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids, _ := drain(seq); len(first) != 1 || len(ids) != 1 || ids[0] != first[0] {
		t.Fatalf("ids = %v, want %v", ids, first)
	}
}
