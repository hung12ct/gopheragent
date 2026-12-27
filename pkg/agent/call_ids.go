package agent

import (
	"context"
	"slices"
)

// assignCallIDs makes the model's call IDs usable as keys and, with
// DeferApprovals, adds approval IDs.
func (al *AgentLoop) assignCallIDs(ctx context.Context, st *iterationState, calls []PendingToolCall) []PendingToolCall {
	calls, changed := withUniqueCallIDs(calls)
	if changed {
		// Speculations are filed by ID, so which call one belongs to is lost.
		st.discardSpeculations(ctx)
	}
	if al.DeferApprovals {
		calls = withApprovalIDs(calls)
	}
	return calls
}

// withUniqueCallIDs returns calls with a fresh ID on each one whose ID is
// empty or already taken by an earlier call. Results are matched to calls by
// ID, so two calls sharing one would share a result and one of them would
// never run. The input is not modified; changed reports whether any ID was
// replaced.
func withUniqueCallIDs(calls []PendingToolCall) (out []PendingToolCall, changed bool) {
	for i := range calls {
		id := calls[i].ID
		if id != "" && !slices.ContainsFunc(calls[:i], func(c PendingToolCall) bool { return c.ID == id }) {
			continue
		}
		if !changed {
			calls, changed = slices.Clone(calls), true
		}
		calls[i].ID = "call_" + newToolCallID()
	}
	return calls, changed
}
