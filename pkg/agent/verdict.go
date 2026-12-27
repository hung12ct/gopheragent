package agent

import (
	"context"
	"log"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

// Ruling is what a permission policy or a person decided about a tool call.
type Ruling string

const (
	// Rulings of the permission policy (AgentLoop.Permissions).
	RulingAllow   Ruling = "allow"
	RulingDeny    Ruling = "deny"
	RulingConfirm Ruling = "confirm" // a person must approve

	// Rulings of the human approval gate.
	RulingApproved  Ruling = "approved"
	RulingDenied    Ruling = "denied"
	RulingTimedOut  Ruling = "timed_out" // no answer within ConfirmHITLTimeout
	RulingCancelled Ruling = "cancelled" // the run was stopped before an answer
	RulingAnswered  Ruling = "answered"  // ResumeWithResults gave the result; the tool did not run
)

// Human reports whether the ruling came from the approval gate rather than
// the policy.
func (r Ruling) Human() bool {
	switch r {
	case RulingApproved, RulingDenied, RulingTimedOut, RulingCancelled, RulingAnswered:
		return true
	}
	return false
}

// Verdict is one ruling on one tool call.
type Verdict struct {
	// CallID is the ID the call runs under: ToolCallEvent.ID, and
	// tools.ToolCallIDFromContext in the tool and in ConfirmHITL. A call
	// deferred for approval gets a new one when Resume picks it up.
	CallID string
	// PendingID is the key for Resume and ResumeWithResults, the same before
	// and after a deferral. For a turn made without DeferApprovals it is
	// the model's ID for the call, which some providers repeat between turns.
	PendingID string
	Tool      string
	ArgsJSON  string
	Ruling    Ruling
	// Resumed marks a human ruling handed to Resume or ResumeWithResults, for
	// which ConfirmHITL was never called.
	Resumed bool
}

// VerdictHook observes rulings on tool calls. It fires when the call is about
// to be run or refused, once for the policy and once for the person if one
// was asked. A PermissionChecker, by contrast, is also consulted to list
// pending approvals and for calls of a model attempt that is then retried. A
// policy without an opinion (PermissionPrompt) is no ruling, and a repeat of a
// gated call in the same wave shares the first one's.
//
// The call waits for the hook. It must be safe for concurrent use.
type VerdictHook func(ctx context.Context, v Verdict)

// WithVerdictHook appends a hook that observes rulings on tool calls.
func WithVerdictHook(h VerdictHook) Option {
	return func(al *AgentLoop) {
		if h == nil {
			return
		}
		al.VerdictHooks = append(al.VerdictHooks, h)
	}
}

// observeVerdict passes one ruling on tc to the VerdictHooks. ctx carries the
// call's ID.
func (al *AgentLoop) observeVerdict(ctx context.Context, tc PendingToolCall, r Ruling, resumed bool) {
	if len(al.VerdictHooks) == 0 {
		return
	}
	v := Verdict{
		CallID: tools.ToolCallIDFromContext(ctx), PendingID: tc.approvalKey(),
		Tool: tc.Name, ArgsJSON: tc.ArgsJSON, Ruling: r, Resumed: resumed,
	}
	for _, h := range al.VerdictHooks {
		safeCallVerdictHook(ctx, h, v)
	}
}

// safeCallVerdictHook keeps a panicking hook from taking down the process:
// tool calls run on their own goroutines.
func safeCallVerdictHook(ctx context.Context, h VerdictHook, v Verdict) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[gopheragent] verdict hook panicked: %v (tool=%q)", r, v.Tool)
		}
	}()
	h(ctx, v)
}

// policyRulings maps the opinions a policy can have; PermissionPrompt has none.
var policyRulings = map[PermissionDecision]Ruling{
	PermissionAllow:   RulingAllow,
	PermissionDeny:    RulingDeny,
	PermissionConfirm: RulingConfirm,
}

// humanRulings maps the gate outcomes that are someone's answer, or the lack
// of one. An unconfigured gate asked nobody, and a deferred call has yet to be
// answered. RulingAnswered comes from gateToolCall: no gate is asked.
var humanRulings = map[hitlOutcome]Ruling{
	hitlApproved:  RulingApproved,
	hitlDenied:    RulingDenied,
	hitlTimedOut:  RulingTimedOut,
	hitlCancelled: RulingCancelled,
}
