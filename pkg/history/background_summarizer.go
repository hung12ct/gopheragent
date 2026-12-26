package history

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"
)

const (
	backgroundSumTriggerThreshold = 20
	// backgroundSumNewMsgThreshold is the min new messages since the last
	// summarization before re-triggering.
	backgroundSumNewMsgThreshold = 10
	// backgroundSumMaxMessages bounds what one summary reads. A session
	// that was never counted (configured late, or stored by an older
	// version) would otherwise send its whole history.
	backgroundSumMaxMessages = 100
	// backgroundSumTimeout ends a summary call that hangs: a session gets
	// no other summary while one is running.
	backgroundSumTimeout = 2 * time.Minute
)

// SummaryProvider represents a very cheap LLM model (e.g., gemini-1.5-flash / gpt-4o-mini)
// exclusively tasked with finding long-term patterns in user requests.
//
// previousSummary is the existing behavioral profile (empty string on first call).
// The implementation should merge new evidence from newMessages into previousSummary
// rather than rebuilding from scratch, saving tokens and preserving accumulated knowledge.
//
// A summary starts when a saved history has grown by enough messages since
// the last one. A caller that trims every save to a fixed length never grows
// it, so its sessions stop being summarized once they reach that length.
type SummaryProvider interface {
	SummarizeBehaviors(ctx context.Context, newMessages []Message, previousSummary string) (string, error)
}

// BackgroundBehaviorSummarizer fires async summarization for a session.
// Only newMessages (since last summarization) are sent to the provider, together
// with the existing previousSummary so the model can do an incremental merge.
// An empty reply is a failure: updateCallback is not called and the caller
// keeps the profile it has.
func BackgroundBehaviorSummarizer(
	sessionKey string,
	newMessages []Message,
	previousSummary string,
	provider SummaryProvider,
	updateCallback func(sessionKey string, newSummary string) error,
) {
	if len(newMessages) == 0 {
		return
	}
	go func() {
		updated, err := summarize(provider, newMessages, previousSummary)
		if err == nil {
			err = updateCallback(sessionKey, updated)
		}
		logSummary(sessionKey, err)
	}()
}

func summarize(provider SummaryProvider, msgs []Message, previous string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), backgroundSumTimeout)
	defer cancel()
	updated, err := provider.SummarizeBehaviors(ctx, msgs, previous)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(updated) == "" {
		return "", errors.New("history: the summary model returned nothing")
	}
	return updated, nil
}

func logSummary(sessionKey string, err error) {
	if err != nil {
		log.Printf("[Background Summarizer] failed for session %q: %v", sessionKey, err)
		return
	}
	log.Printf("[Background Summarizer] profile updated for session %q", sessionKey)
}

// summaryRun is one summary in flight.
type summaryRun struct {
	msgs     []Message
	previous string // the profile it merges into
	upTo     int    // the session's message count when it started
}

// summaryRuns holds the summary in flight for each session, at most one: two
// at once would merge into the same profile and the later would drop what the
// earlier learned. The manager's lock guards it.
type summaryRuns map[string]*summaryRun

// begin starts a run over the messages after index counted when enough of
// them are new and none is running, and returns nil otherwise. msgs must not
// be edited in place afterwards.
func (r summaryRuns) begin(sessionKey string, msgs []Message, counted int, previous string) *summaryRun {
	n := len(msgs)
	if n < backgroundSumTriggerThreshold || n < counted+backgroundSumNewMsgThreshold || r[sessionKey] != nil {
		return nil
	}
	run := &summaryRun{msgs: msgs[max(counted, n-backgroundSumMaxMessages, 0):], previous: previous, upTo: n}
	r[sessionKey] = run
	return run
}

// end removes run and reports whether it was still the session's run. It is
// not after a Delete, whose session (or a new one under the same key) must
// not receive the deleted user's profile.
func (r summaryRuns) end(sessionKey string, run *summaryRun) bool {
	if r[sessionKey] != run {
		return false
	}
	delete(r, sessionKey)
	return true
}

// countAfterSave is the summarized count of a session just saved with n
// messages. A history cut below the count (a regenerated turn, a compaction)
// holds only new messages from there on.
func countAfterSave(counted, n int) int { return min(counted, n) }

// MockSummaryProvider is a stub for tests — no API key required.
type MockSummaryProvider struct{}

func (m *MockSummaryProvider) SummarizeBehaviors(_ context.Context, _ []Message, previous string) (string, error) {
	if previous != "" {
		return previous + " (updated)", nil
	}
	return "User prefers strictly typed Go code, direct responses, no filler text.", nil
}
