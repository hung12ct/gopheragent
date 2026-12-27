package auditlog

import (
	"context"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// auditedLoop is a loop whose tool runs and verdicts are recorded in f.
func auditedLoop(t *testing.T, tool tools.Tool, policy agent.PermissionChecker, llm agent.LLMProvider, f *fakeEmitter) *agent.AgentLoop {
	t.Helper()
	reg := tools.NewRegistry()
	if err := reg.Register(tools.Chain(tool, ToolMiddleware(f))); err != nil {
		t.Fatal(err)
	}
	loop := agent.New(history.NewInMemSessionManager("s"), reg, llm)
	loop.Permissions = policy
	loop.VerdictHooks = append(loop.VerdictHooks, AuditVerdicts(f, WithAllowDecisions()))
	return loop
}

func split(t *testing.T, events []Event) (policy []PolicyDecision, human []ApprovalDecision, runs []ToolInvocation) {
	t.Helper()
	for _, e := range events {
		switch e := e.(type) {
		case PolicyDecision:
			policy = append(policy, e)
		case ApprovalDecision:
			human = append(human, e)
		case ToolInvocation:
			runs = append(runs, e)
		default:
			t.Fatalf("unexpected record %T", e)
		}
	}
	return policy, human, runs
}

// Deferred approvals are the ones that take longest and matter most.
func TestAuditVerdicts_ApprovalGivenOnResume(t *testing.T) {
	for _, approve := range []bool{true, false} {
		f := &fakeEmitter{}
		loop := auditedLoop(t, &gatedTool{}, fixedPolicy(agent.PermissionConfirm), &gateOnce{}, f)
		loop.DeferApprovals = true
		_, _ = loop.RunIteration(actorCtx(), "s1", "go")
		if policy, human, runs := split(t, f.events); len(policy) != 1 || len(human) != 0 || len(runs) != 0 {
			t.Fatalf("first run recorded %+v", f.events)
		}
		f.events = nil

		pending, err := loop.PendingApprovals(actorCtx(), "s1")
		if err != nil || len(pending) != 1 {
			t.Fatalf("PendingApprovals = %+v, %v", pending, err)
		}
		if len(f.events) != 0 {
			t.Fatalf("listing pending approvals decided nothing, yet recorded %+v", f.events)
		}

		approver := WithActor(context.Background(), Actor{TenantID: "acme", UserID: "boss"})
		seq, err := loop.Resume(approver, "s1", map[string]bool{pending[0].ID: approve})
		if err != nil {
			t.Fatal(err)
		}
		for range seq {
		}
		policy, human, runs := split(t, f.events)
		want := DecisionDenied
		if approve {
			want = DecisionApproved
		}
		if len(policy) != 1 || len(human) != 1 || human[0].Decision != want || human[0].ActorID != "boss" || human[0].SessionID != "s1" {
			t.Fatalf("resumed run recorded %+v, want one policy ruling and boss's %q", f.events, want)
		}
		if human[0].CallID == "" || policy[0].CallID != human[0].CallID {
			t.Fatalf("policy %q and approval %q are not tied to one call", policy[0].CallID, human[0].CallID)
		}
		if approve && (len(runs) != 1 || runs[0].CallID != human[0].CallID) {
			t.Fatalf("run %+v is not tied to its approval %q", runs, human[0].CallID)
		}
	}
}

// A live approval is recorded by AuditConfirm, under the call's ID, and only
// there.
func TestAuditVerdicts_LiveApprovalIsRecordedOnce(t *testing.T) {
	f := &fakeEmitter{}
	loop := auditedLoop(t, &gatedTool{}, nil, &gateOnce{}, f)
	loop.ConfirmHITL = AuditConfirm(func(context.Context, string, string) bool { return true }, f)
	if _, err := loop.RunIteration(actorCtx(), "s1", "go"); err != nil {
		t.Fatal(err)
	}
	_, human, runs := split(t, f.events)
	if len(human) != 1 || len(runs) != 1 || human[0].CallID == "" || human[0].CallID != runs[0].CallID {
		t.Fatalf("recorded %+v, want one approval and one run with the same call ID", f.events)
	}
}

func TestAuditVerdicts_Levels(t *testing.T) {
	for _, tc := range []struct {
		verdict agent.PermissionDecision
		opts    []Option
		want    Decision // "" = no record
	}{
		{agent.PermissionDeny, nil, DecisionDeny},
		{agent.PermissionConfirm, nil, DecisionConfirm},
		{agent.PermissionAllow, nil, ""},
		{agent.PermissionAllow, []Option{WithAllowDecisions()}, DecisionAllow},
		{agent.PermissionPrompt, []Option{WithAllowDecisions()}, ""},
	} {
		f := &fakeEmitter{}
		loop := auditedLoop(t, &stubTool{name: "wire"}, fixedPolicy(tc.verdict), &gateOnce{}, f)
		loop.VerdictHooks = []agent.VerdictHook{AuditVerdicts(f, tc.opts...)}
		_, _ = loop.RunIteration(actorCtx(), "s1", "go")
		policy, _, _ := split(t, f.events)
		if tc.want == "" && len(policy) != 0 || tc.want != "" && (len(policy) != 1 || policy[0].Decision != tc.want) {
			t.Fatalf("verdict %v recorded %+v, want %q", tc.verdict, policy, tc.want)
		}
	}
}
