package agent

import (
	"fmt"
	"hash/fnv"
	"strings"
	"sync"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// loopKillThreshold is the number of identical consecutive calls before the loop is killed.
const loopKillThreshold = 5

// loopWarnThreshold is the number of identical consecutive calls before a warning is injected.
const loopWarnThreshold = 3

// maxRecentCalls bounds the ring buffer holding the most recent tool calls
// inspected for loop detection. 30 is empirically enough to catch every
// pattern the detector cares about while keeping the struct cache-friendly.
const maxRecentCalls = 30

// loopWarnPrefix opens every anti-loop warning Detect emits. Both the warning
// format strings below and loopWarnMarker derive from it so the two can never
// drift apart — editing the wording can't silently break the strip.
const loopWarnPrefix = "[SYSTEM WARNING:"

// loopWarnMarker is the boundary at which detectLoops' appended warning begins
// in a persisted tool result ("\n\n" + warning). The live path hashes the raw
// result (the warning is appended afterwards), but loopDetectorFromHistory
// re-reads the persisted content, which carries the warning. Because the
// warning embeds the consecutive count ("3 times" vs "4 times"), each
// persisted result would otherwise hash differently, so the kill threshold
// could never be reached across turns. Stripping it restores byte-identity
// with the live path.
const loopWarnMarker = "\n\n" + loopWarnPrefix

// stripLoopWarning removes the anti-loop warning suffix appended to a persisted
// tool result so its hash matches the live raw result the model first saw.
// The detector appends at most one warning, at the very end, so only a final
// marker followed by exactly one closed, single-line warning is cut; a result
// that merely contains the marker text (a log, a transcript) is left intact.
func stripLoopWarning(content string) string {
	i := strings.LastIndex(content, loopWarnMarker)
	if i < 0 {
		return content
	}
	tail := content[i+len(loopWarnMarker):]
	if strings.IndexByte(tail, '\n') >= 0 || strings.IndexByte(tail, ']') != len(tail)-1 {
		return content
	}
	return content[:i]
}

// callEntry records a single tool invocation for loop detection. Hashes are
// FNV-64 sums of args/result — equality is the only operation performed on
// them, so cryptographic strength buys nothing.
type callEntry struct {
	ToolName   string
	ArgsHash   uint64
	ResultHash uint64
	// Turn identifies the assistant message (one model decision) the call
	// came from. Calls of one turn never count toward each other's streak,
	// so a parallel fan-out is one decision, not a loop.
	Turn uint32
	// Prior marks a call seeded from before the latest user message. It
	// counts toward the warning but never toward the kill: a user asking
	// the same question again is not the model being stuck.
	Prior bool
	// Answered marks a result a person or the host gave (ResumeWithResults).
	// Equal answers to different calls are not a streak, nor are different
	// answers to the same one.
	Answered bool
}

func hashStr(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// loopDetector acts as an Agent Supervisor watching for infinite spirals.
// Safe for concurrent use. The ring buffer is fixed-size so recording never
// allocates; eviction is implicit (newest write overwrites oldest entry).
type loopDetector struct {
	mu    sync.Mutex
	ring  [maxRecentCalls]callEntry
	head  int // index of the next write
	count int // number of valid entries (capped at maxRecentCalls)
	turn  uint32
}

// newLoopDetector creates a fresh loop detector. Create one per agent run.
func newLoopDetector() *loopDetector {
	return &loopDetector{}
}

// loopDetectorFromHistory builds a loop detector pre-seeded with the tool
// calls in msgs, so loops that span StartChat / Regenerate / Continue / Resume
// entries are caught: a model calling the same query tool on the same empty
// result across four separate turns never trips a per-turn detector.
//
// Seeding mirrors the live path exactly (see detectLoops): each assistant
// message is one turn, its calls pair with the contiguous tool messages after
// it (the k-th call of an ID with the k-th result for it, so providers that
// reuse IDs within a turn pair correctly), and only results carrying a
// CorrelationID count — those are the calls that ran or hit the cache.
// Refusals, budget drops, abort seals and dangling-call patches never ran
// and are skipped, as are results marked Pending (a poll of running work).
// Calls before the latest user message are marked Prior.
func loopDetectorFromHistory(msgs []history.Message) *loopDetector {
	ld := newLoopDetector()
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			lastUser = i
			break
		}
	}
	for i := seedStart(msgs); i < len(msgs); i++ {
		if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		ld.BeginTurn()
		ld.seedTurn(msgs[i].ToolCalls, toolBlockAfter(msgs, i), i < lastUser)
	}
	return ld
}

// seedStart returns the index of the oldest assistant message whose calls
// can still be in the ring once every later one is seeded. Older calls
// would be evicted anyway, so hashing them is wasted work.
func seedStart(msgs []history.Message) int {
	n := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		n += len(msgs[i].ToolCalls)
		if n >= maxRecentCalls {
			return i
		}
	}
	return 0
}

// toolBlockAfter returns the contiguous tool messages following msgs[i].
func toolBlockAfter(msgs []history.Message, i int) []history.Message {
	j := i + 1
	for j < len(msgs) && msgs[j].Role == "tool" {
		j++
	}
	return msgs[i+1 : j]
}

// seedTurn records one assistant turn's executed calls in call order.
func (ld *loopDetector) seedTurn(calls []history.ToolCall, block []history.Message, prior bool) {
	for j, tc := range calls {
		occ := 0
		for _, prev := range calls[:j] {
			if prev.ID == tc.ID {
				occ++
			}
		}
		res, ok := nthResult(block, tc.ID, occ)
		if !ok || res.CorrelationID == "" || res.Pending {
			continue
		}
		e := newCallEntry(tc.Name, tc.Arguments, stripLoopWarning(res.Content))
		e.Answered = res.Answered
		ld.record(e, prior)
	}
}

// nthResult returns the n-th (0-based) tool message in block answering id.
func nthResult(block []history.Message, id string, n int) (history.Message, bool) {
	for _, m := range block {
		if m.ToolCallID != id {
			continue
		}
		if n == 0 {
			return m, true
		}
		n--
	}
	return history.Message{}, false
}

func newCallEntry(toolName, argsJSON, result string) callEntry {
	return callEntry{ToolName: toolName, ArgsHash: hashStr(argsJSON), ResultHash: hashStr(result)}
}

// BeginTurn starts a new model decision: calls recorded from now on belong
// to it. Call once per assistant message, before recording its calls.
func (ld *loopDetector) BeginTurn() {
	ld.mu.Lock()
	ld.turn++
	ld.mu.Unlock()
}

// record stamps e with the current turn and writes it to the ring.
func (ld *loopDetector) record(e callEntry, prior bool) {
	ld.mu.Lock()
	ld.recordLocked(e, prior)
	ld.mu.Unlock()
}

func (ld *loopDetector) recordLocked(e callEntry, prior bool) {
	e.Turn, e.Prior = ld.turn, prior
	ld.ring[ld.head] = e
	ld.head = (ld.head + 1) % maxRecentCalls
	if ld.count < maxRecentCalls {
		ld.count++
	}
}

// AddAndDetect records an executed call of the current turn and reports, in
// the same critical section, a warning to inject or an error that should
// kill the run. argsJSON is the model's own (unsubstituted) arguments;
// answered is history.Message.Answered.
func (ld *loopDetector) AddAndDetect(toolName, argsJSON, result string, answered bool) (warning string, killErr error) {
	e := newCallEntry(toolName, argsJSON, result)
	e.Answered = answered
	ld.mu.Lock()
	defer ld.mu.Unlock()
	ld.recordLocked(e, false)
	return ld.detectLocked()
}

// Detect evaluates the newest entry without recording anything.
func (ld *loopDetector) Detect() (warning string, killErr error) {
	ld.mu.Lock()
	defer ld.mu.Unlock()
	return ld.detectLocked()
}

// Len returns the number of entries currently held by the ring buffer.
// Useful for tests and observability; caps at maxRecentCalls.
func (ld *loopDetector) Len() int {
	ld.mu.Lock()
	defer ld.mu.Unlock()
	return ld.count
}

// at returns the entry k positions before the most recent write.
// Caller must hold ld.mu.
func (ld *loopDetector) at(k int) callEntry {
	idx := (ld.head - 1 - k + maxRecentCalls) % maxRecentCalls
	return ld.ring[idx]
}

// loopStreak counts matching turns: each turn adds at most one, and only
// non-Prior turns count toward current (the kill).
type loopStreak struct {
	all, current int
	lastTurn     uint32
}

func (s *loopStreak) credit(e callEntry) {
	if e.Turn == s.lastTurn {
		return
	}
	s.lastTurn = e.Turn
	s.all++
	if !e.Prior {
		s.current++
	}
}

// detectLocked walks back from the newest entry over the contiguous run of
// calls to the same tool. Caller must hold ld.mu.
func (ld *loopDetector) detectLocked() (warning string, killErr error) {
	if ld.count == 0 {
		return "", nil
	}
	last := ld.at(0)
	// The newest call is itself one same-args turn; same-result counts
	// only other-args calls.
	sameArgs := loopStreak{lastTurn: last.Turn, all: 1}
	if !last.Prior {
		sameArgs.current = 1
	}
	sameResult := loopStreak{lastTurn: last.Turn}

	for k := 1; k < ld.count; k++ {
		prev := ld.at(k)
		if prev.Turn == last.Turn {
			continue // a sibling of the newest call: same decision
		}
		if prev.ToolName != last.ToolName {
			break
		}
		// Same tool + same args, regardless of result. The result is
		// deliberately not part of this predicate: sub-agent tools
		// (CallSQLAgentTool) run their own nested LLM loop and return a
		// natural-language summary whose wording drifts run-to-run, so
		// re-dispatching identical args yields a different ResultHash every
		// time. Keying this counter on the result too (as it once did) left
		// that case matching neither branch, so the kill threshold was
		// unreachable — Phin saw call_sql_agent fire 7x with identical args
		// without the detector ever warning.
		if prev.ArgsHash == last.ArgsHash {
			if last.Answered && prev.Answered && prev.ResultHash != last.ResultHash {
				continue // "anything else?" with a new answer each time
			}
			sameArgs.credit(prev)
			continue
		}
		// Different args but an identically-unhelpful result: flailing with
		// varied inputs against the same brick wall.
		if prev.ResultHash == last.ResultHash && !last.Answered && !prev.Answered {
			sameResult.credit(prev)
		}
	}

	if sameArgs.current >= loopKillThreshold {
		return "", fmt.Errorf("agent stuck in identical loop calling %s with same args", last.ToolName)
	} else if sameArgs.all >= loopWarnThreshold {
		return fmt.Sprintf(loopWarnPrefix+" You have called %s with the exact same arguments %d times consecutively. STOP doing this and try a different approach.]", last.ToolName, sameArgs.all), nil
	}

	if sameResult.current >= loopKillThreshold {
		return "", fmt.Errorf("agent stuck in identical-result loop calling %s", last.ToolName)
	} else if sameResult.all >= loopWarnThreshold {
		return fmt.Sprintf(loopWarnPrefix+" You have called %s with different arguments, but the outcome is identically unhelpful %d times in a row. Re-evaluate your overall strategy.]", last.ToolName, sameResult.all), nil
	}

	return "", nil
}
