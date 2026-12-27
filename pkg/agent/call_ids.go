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
// empty or shared. Results are matched to calls by ID, so two calls sharing
// one would share a result and one of them would never run. The first is
// renamed, too: an <output_of:...> reference to the shared ID is ambiguous and
// must fail to resolve rather than pick a call. The input is not modified;
// changed reports whether any ID was replaced.
func withUniqueCallIDs(calls []PendingToolCall) (out []PendingToolCall, changed bool) {
	out = calls
	for i := range calls {
		same := func(c PendingToolCall) bool { return c.ID == calls[i].ID }
		if calls[i].ID != "" && !slices.ContainsFunc(calls[:i], same) && !slices.ContainsFunc(calls[i+1:], same) {
			continue
		}
		if !changed {
			out, changed = slices.Clone(calls), true
		}
		out[i].ID = "call_" + newToolCallID()
	}
	return out, changed
}
