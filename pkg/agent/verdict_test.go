package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

type verdictLog struct {
	mu   sync.Mutex
	seen []Verdict
}

func (l *verdictLog) hook(_ context.Context, v Verdict) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, v)
}

type alwaysPolicy PermissionDecision

func (p alwaysPolicy) Check(context.Context, string, string) PermissionDecision {
	return PermissionDecision(p)
}

func TestVerdictHook_HumanRulings(t *testing.T) {
	waits := func(ctx context.Context, _, _ string) bool { <-ctx.Done(); return false }
	for _, tc := range []struct {
		name    string
		confirm ConfirmFunc
		stop    bool // cancel the run while it waits
		want    []Ruling
	}{
		{"approved", func(context.Context, string, string) bool { return true }, false, []Ruling{RulingConfirm, RulingApproved}},
		{"denied", func(context.Context, string, string) bool { return false }, false, []Ruling{RulingConfirm, RulingDenied}},
		{"timed out", waits, false, []Ruling{RulingConfirm, RulingTimedOut}},
		{"cancelled", waits, true, []Ruling{RulingConfirm, RulingCancelled}},
		{"nobody to ask", nil, false, []Ruling{RulingConfirm}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loop, _ := setup(&scriptProvider{turns: []LLMResult{
				{ToolCalls: []PendingToolCall{{ID: "c1", Name: "wipe", ArgsJSON: `{}`}}},
				{Content: "ok"},
			}}, &sideEffectTool{name: "wipe"})
			var log verdictLog
			WithVerdictHook(func(context.Context, Verdict) { panic("must not end the process") })(loop)
			WithVerdictHook(log.hook)(loop)
			loop.Permissions = alwaysPolicy(PermissionConfirm)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var asked string
			if tc.confirm != nil {
				loop.ConfirmHITL = func(ctx context.Context, name, args string) bool {
					asked = tools.ToolCallIDFromContext(ctx)
					if tc.stop {
						cancel()
					}
					return tc.confirm(ctx, name, args)
				}
			}
			if !tc.stop {
				loop.ConfirmHITLTimeout = 20 * time.Millisecond
			}
			_, _ = loop.RunIteration(ctx, "s1", "go")
			if len(log.seen) != len(tc.want) {
				t.Fatalf("verdicts = %+v, want %v", log.seen, tc.want)
			}
			for i, v := range log.seen {
				if v.Ruling != tc.want[i] || v.PendingID != "c1" || v.Tool != "wipe" || v.Resumed || v.CallID == "" || v.CallID != log.seen[0].CallID {
					t.Errorf("verdict %d = %+v, want %s under one call ID", i, v, tc.want[i])
				}
			}
			if tc.confirm != nil && asked != log.seen[0].CallID {
				t.Errorf("ConfirmHITL saw call ID %q, verdicts %q", asked, log.seen[0].CallID)
			}
		})
	}
}
