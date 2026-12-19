package agent

import (
	"context"
	"fmt"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// ForkAtLastUser creates a branch that keeps everything before the most recent
// user message in sessionKey. This is the "redo my last turn" shortcut: after
// forking, the caller can append a new user message to the new session and run
// the loop again.
//
// Uses the store's own Fork when sm implements SessionForker. Any other
// store gets the same branch from a load and a save: the messages are
// copied up to a safe boundary under a new key, and anything else the store
// keeps per session (a behavior summary, a title) is not.
// Fails if the session has no user messages or the store fails.
func ForkAtLastUser(ctx context.Context, sm SessionManager, sessionKey string) (string, error) {
	msgs, err := sm.History(ctx, sessionKey)
	if err != nil {
		return "", fmt.Errorf("agent: ForkAtLastUser: load history: %w", err)
	}
	at := lastUserIndex(msgs)
	if at < 0 {
		return "", fmt.Errorf("agent: ForkAtLastUser: session %q has no user messages", sessionKey)
	}
	if forker, ok := sm.(SessionForker); ok {
		return forker.Fork(ctx, sessionKey, at)
	}
	newKey := sessionKey + "-fork-" + newToolCallID()
	end := history.SafeTruncate(msgs, at)
	if err := sm.SaveHistory(ctx, newKey, msgs[:end:end]); err != nil {
		return "", fmt.Errorf("agent: ForkAtLastUser: save %q: %w", newKey, err)
	}
	return newKey, nil
}
