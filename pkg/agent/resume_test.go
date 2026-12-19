package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// deferredLoop builds a DeferApprovals loop over sm whose ConfirmHITL fails
// the test: a deferred gate must never block on it.
func deferredLoop(t *testing.T, sm *history.InMemSessionManager, provider LLMProvider, toolList ...tools.Tool) *AgentLoop {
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
	if len(ids) != 1 || ids[0] != "c1" {
		t.Fatalf("ActionRequired IDs = %v, want [c1]", ids)
	}
	if wipe.runs.Load() != 0 || read.runs.Load() != 1 {
		t.Fatalf("runs wipe=%d read=%d, want 0 and 1", wipe.runs.Load(), read.runs.Load())
	}

	// A fresh loop over the same store stands in for a restarted process.
	second := deferredLoop(t, sm, &scriptProvider{turns: []LLMResult{{Content: "wiped"}}}, wipe, read)
	pending, err := second.PendingApprovals(context.Background(), "s1")
	if err != nil || len(pending) != 1 || pending[0].ID != "c1" {
		t.Fatalf("PendingApprovals = %v, %v; want [c1]", pending, err)
	}
	seq, err := second.Resume(context.Background(), "s1", map[string]bool{"c1": true})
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

	if _, err := loop.Resume(context.Background(), "s1", map[string]bool{"nope": true}); !errors.Is(err, ErrUnknownApproval) {
		t.Fatalf("unknown ID error = %v, want ErrUnknownApproval", err)
	}
	seq, err := loop.Resume(context.Background(), "s1", map[string]bool{"c1": false})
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
	if _, err := loop.Resume(context.Background(), "s1", map[string]bool{"c2": false}); !errors.Is(err, ErrUnknownApproval) {
		t.Fatalf("decision for ungated call: err = %v, want ErrUnknownApproval", err)
	}

	seq, err := loop.Resume(context.Background(), "s1", map[string]bool{"c1": true})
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

	seq, err := loop.Resume(context.Background(), "s1", map[string]bool{"c1": true})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	ids, err := drain(seq)
	if !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || ids[0] != "c2" {
		t.Fatalf("partial resume: ids=%v err=%v, want [c2] and ErrApprovalPending", ids, err)
	}
	if wipe.runs.Load() != 1 {
		t.Fatalf("wipe ran %d times, want 1", wipe.runs.Load())
	}
	pending, _ := loop.PendingApprovals(context.Background(), "s1")
	if len(pending) != 1 || pending[0].ID != "c2" {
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
	if err != nil || len(pending) != 1 || pending[0].ID != "c2" || pending[0].ArgsJSON != `{"path":"/etc/passwd"}` {
		t.Fatalf("PendingApprovals = %+v, %v; want c2 with its resolved path", pending, err)
	}
	seq, err := loop.Resume(ctx, "s1", map[string]bool{"c2": true})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if ids, err := drain(seq); !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || ids[0] != "c3" {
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
	if !errors.Is(err, ErrApprovalPending) || len(ids) != 1 || ids[0] != "a" {
		t.Fatalf("run asked for %v, err=%v; want [a]", ids, err)
	}
	pending, err := loop.PendingApprovals(ctx, "s1")
	if err != nil || len(pending) != 2 {
		t.Fatalf("PendingApprovals = %+v, %v; want a and b", pending, err)
	}
	seq, err := loop.Resume(ctx, "s1", map[string]bool{"a": true, "b": true})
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
	seq, err := loop.Resume(ctx, "s1", map[string]bool{"w": true})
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
