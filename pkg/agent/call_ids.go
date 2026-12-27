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
		calls = slices.Clone(calls)
		for i := range calls {
			calls[i].approvalID = newToolCallID()
		}
	}
	return calls
}

// withUniqueCallIDs gives a fresh ID to every call whose ID is empty or
// shared, since results are matched to calls by ID. All sharers are renamed, so
// an ambiguous <output_of:...> fails instead of picking one. calls is not
// modified.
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
