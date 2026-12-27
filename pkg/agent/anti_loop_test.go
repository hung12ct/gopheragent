package agent

import (
	"context"
	"fmt"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// turnDetect records one call as its own model decision (one assistant
// message) and returns the verdict.
func turnDetect(ld *loopDetector, name, args, result string) (string, error) {
	ld.BeginTurn()
	return ld.AddAndDetect(name, args, result, false)
}

// addTurn is turnDetect for callers that check the verdict later via Detect.
func addTurn(ld *loopDetector, name, args, result string) {
	_, _ = turnDetect(ld, name, args, result)
}

// ranResult is a stored tool result of a call that executed.
func ranResult(id, content string) history.Message {
	return history.Message{Role: "tool", ToolCallID: id, Content: content, CorrelationID: "corr-" + id}
}

func TestLoopDetector_FanOutIsOneDecision(t *testing.T) {
	// One assistant message fanning out over six calls that all answer
	// "ok" is one decision, not a loop.
	ld := newLoopDetector()
	ld.BeginTurn()
	for i := range 6 {
		warn, err := ld.AddAndDetect("save", fmt.Sprintf(`{"item":%d}`, i), "ok", false)
		if err != nil || warn != "" {
			t.Fatalf("call %d of one fan-out flagged: warn=%q err=%v", i, warn, err)
		}
	}
	for range 6 {
		if warn, err := ld.AddAndDetect("save", `{"item":0}`, "ok", false); err != nil || warn != "" {
			t.Fatalf("identical siblings flagged: warn=%q err=%v", warn, err)
		}
	}
}

func TestLoopDetectorFromHistory_PriorUserTurnsWarnButNeverKill(t *testing.T) {
	// The user asks the same thing on every turn; the model calls the same
	// tool once per turn. Earlier user turns may warn, never kill.
	var msgs []history.Message
	for i := range loopKillThreshold + 2 {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			history.Message{Role: "user", Content: "is the build done?"},
			history.Message{Role: "assistant", ToolCalls: []history.ToolCall{{ID: id, Name: "build_status", Arguments: `{}`}}},
			ranResult(id, "running"),
			history.Message{Role: "assistant", Content: "Still running."},
		)
	}
	msgs = append(msgs, history.Message{Role: "user", Content: "is the build done?"})
	ld := loopDetectorFromHistory(msgs)
	warn, err := turnDetect(ld, "build_status", `{}`, "running")
	if err != nil {
		t.Fatalf("a call the user asked for again must not be killed: %v", err)
	}
	if warn == "" {
		t.Fatal("earlier user turns should still count toward the warning")
	}
	// Within the current user turn the kill threshold still applies.
	for range loopKillThreshold - 1 {
		_, err = turnDetect(ld, "build_status", `{}`, "running")
	}
	if err == nil {
		t.Fatal("expected a kill after loopKillThreshold identical calls within the current user turn")
	}
}

func TestLoopDetectorFromHistory_SkipsCallsThatNeverRan(t *testing.T) {
	// Two calls ran, two were refused or dropped (no CorrelationID): only
	// the two that ran are seeded, as the live path would have counted.
	msgs := []history.Message{
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "a", Name: "t", Arguments: `{}`}, {ID: "b", Name: "t", Arguments: `{}`},
			{ID: "c", Name: "t", Arguments: `{}`}, {ID: "d", Name: "t", Arguments: `{}`},
		}},
		ranResult("a", "r"), ranResult("b", "r"),
		{Role: "tool", ToolCallID: "c", Content: "tools: dropped by per-turn tool-call budget", IsError: true},
		{Role: "tool", ToolCallID: "d", Content: "permission denied", IsError: true},
	}
	if got := loopDetectorFromHistory(msgs).Len(); got != 2 {
		t.Fatalf("seeded %d entries, want 2 (only calls that ran)", got)
	}
}

func TestLoopDetectorFromHistory_PairsReusedIDsInOrder(t *testing.T) {
	// Providers that reuse a call ID within a turn (Gemini uses the tool
	// name) pair the k-th call with the k-th result for that ID.
	msgs := []history.Message{
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "search", Name: "search", Arguments: `{"q":"a"}`},
			{ID: "search", Name: "search", Arguments: `{"q":"b"}`},
		}},
		ranResult("search", "result a"), ranResult("search", "result b"),
	}
	ld := loopDetectorFromHistory(msgs)
	if got, want := ld.at(1).ResultHash, hashStr("result a"); got != want {
		t.Fatal("first call paired with the wrong result")
	}
	if got, want := ld.at(0).ResultHash, hashStr("result b"); got != want {
		t.Fatal("second call paired with the wrong result")
	}
}

func TestLoopDetector_NoFalsePositiveBelowThreshold(t *testing.T) {
	ld := newLoopDetector()
	addTurn(ld, "tool1", `{"a":1}`, "result1")
	addTurn(ld, "tool1", `{"a":1}`, "result1")

	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("unexpected kill: %v", err)
	}
	if warn != "" {
		t.Fatalf("unexpected warning below threshold: %s", warn)
	}
}

func TestLoopDetector_WarnOnIdenticalLoop(t *testing.T) {
	ld := newLoopDetector()
	for i := 0; i < loopWarnThreshold; i++ {
		addTurn(ld, "tool1", `{"a":1}`, "same_result")
	}

	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("should warn, not kill: %v", err)
	}
	if warn == "" {
		t.Fatal("expected warning for identical loop")
	}
}

func TestLoopDetector_KillOnIdenticalLoop(t *testing.T) {
	ld := newLoopDetector()
	for i := 0; i < loopKillThreshold; i++ {
		addTurn(ld, "tool1", `{"a":1}`, "same_result")
	}

	_, err := ld.Detect()
	if err == nil {
		t.Fatal("expected kill error for identical loop")
	}
}

func TestLoopDetector_WarnOnSameResultDifferentArgs(t *testing.T) {
	ld := newLoopDetector()
	// Need loopWarnThreshold+1 calls: the last call's self-match counts as "identical" not "sameResult",
	// so sameResultCount is (total - 1). We need sameResultCount >= loopWarnThreshold.
	for i := 0; i < loopWarnThreshold+1; i++ {
		addTurn(ld, "tool1", fmt.Sprintf(`{"attempt":%d,"padding":"unique-%d"}`, i, i*1000), "brick_wall")
	}

	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("should warn, not kill: %v", err)
	}
	if warn == "" {
		t.Fatal("expected warning for same-result loop")
	}
}

func TestLoopDetector_SameArgsVaryingResult(t *testing.T) {
	// Regression (Phin call_sql_agent loop): a sub-agent tool wraps its own LLM,
	// so re-dispatching identical args returns a slightly different summary — a
	// different ResultHash — each run. Phin saw call_sql_agent fire 7x with the
	// exact same args without the detector ever warning or killing, because the
	// old same-args counter also required a matching result. The same-args
	// streak must trip warn at loopWarnThreshold and kill at loopKillThreshold
	// regardless of result.
	const args = `{"query":"SELECT * FROM tagby.sns_info LIMIT 10"}`

	ld := newLoopDetector()
	for i := 0; i < loopWarnThreshold; i++ {
		addTurn(ld, "call_sql_agent", args, fmt.Sprintf("Here are 10 rows (phrasing %d).", i))
	}
	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("should warn, not kill at warn threshold: %v", err)
	}
	if warn == "" {
		t.Fatal("expected warning for same-args/varying-result loop")
	}

	for i := loopWarnThreshold; i < loopKillThreshold; i++ {
		addTurn(ld, "call_sql_agent", args, fmt.Sprintf("Here are 10 rows (phrasing %d).", i))
	}
	if _, err := ld.Detect(); err == nil {
		t.Fatal("expected kill after loopKillThreshold same-args calls with varying results")
	}
}

func TestLoopDetector_BreakOnDifferentTool(t *testing.T) {
	ld := newLoopDetector()
	addTurn(ld, "tool_a", `{"a":1}`, "r1")
	addTurn(ld, "tool_a", `{"a":1}`, "r1")
	addTurn(ld, "tool_a", `{"a":1}`, "r1")
	addTurn(ld, "tool_b", `{"b":1}`, "r2") // different tool breaks streak

	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("unexpected kill: %v", err)
	}
	if warn != "" {
		t.Fatalf("unexpected warning after tool change: %s", warn)
	}
}

func TestLoopDetector_MaxCapacity(t *testing.T) {
	ld := newLoopDetector()
	for i := 0; i < 50; i++ {
		addTurn(ld, "tool1", `{}`, "r")
	}
	if got := ld.Len(); got > 30 {
		t.Fatalf("expected max 30 entries, got %d", got)
	}
}

// ── Benchmarks ────────────────────────────────────────────────────────────────

func BenchmarkLoopDetector_AddAndDetect(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ld := newLoopDetector()
		for j := 0; j < 10; j++ {
			addTurn(ld, "tool1", `{"q":"search"}`, "some result text")
		}
		ld.Detect()
	}
}

func TestLoopDetectorFromHistory_SeedsAcrossTurns(t *testing.T) {
	// Reproduce Phin's pain: Claude calls mongo_sample with the same args
	// on the same empty collection across three prior turns. A fresh
	// detector resets each turn and never warns. The seeded detector
	// counts those prior calls so the 3rd identical call in the new turn
	// trips the loopWarnThreshold immediately.
	msgs := []history.Message{
		{Role: "user", Content: "look at the empty collection"},
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "1", Name: "mongo_sample", Arguments: `{"coll":"x"}`},
		}},
		ranResult("1", "[]"),
		{Role: "assistant", Content: "Empty."},
		{Role: "user", Content: "look again"},
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "2", Name: "mongo_sample", Arguments: `{"coll":"x"}`},
		}},
		ranResult("2", "[]"),
		{Role: "assistant", Content: "Still empty."},
	}
	ld := loopDetectorFromHistory(msgs)
	if ld.Len() != 2 {
		t.Fatalf("expected 2 seeded entries, got %d", ld.Len())
	}
	// Simulate a third identical call in the current turn — should warn.
	addTurn(ld, "mongo_sample", `{"coll":"x"}`, "[]")
	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("unexpected kill: %v", err)
	}
	if warn == "" {
		t.Fatal("expected cross-turn warning after seeding two prior identical calls and adding one more")
	}
}

func TestLoopDetectorFromHistory_DanglingToolUseSkipped(t *testing.T) {
	// An assistant tool_use without a matching tool result (interrupted
	// turn, partial truncation) must not be seeded — there's no
	// ResultHash to count against future identical calls.
	msgs := []history.Message{
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "orphan", Name: "mongo_sample", Arguments: `{"coll":"x"}`},
		}},
	}
	ld := loopDetectorFromHistory(msgs)
	if ld.Len() != 0 {
		t.Fatalf("dangling tool_use must not seed; got Len=%d", ld.Len())
	}
}

func TestLoopDetectorFromHistory_DifferentTrailingToolNoFalsePositive(t *testing.T) {
	// Many prior calls to tool_A; the current turn calls tool_B. Detect()
	// must not flag tool_B as a loop just because the ring is full of tool_A.
	msgs := []history.Message{}
	for i := 0; i < loopKillThreshold+1; i++ {
		id := fmt.Sprintf("a%d", i)
		msgs = append(msgs,
			history.Message{Role: "assistant", ToolCalls: []history.ToolCall{
				{ID: id, Name: "tool_a", Arguments: `{"x":1}`},
			}},
			ranResult(id, "same"),
		)
	}
	ld := loopDetectorFromHistory(msgs)
	addTurn(ld, "tool_b", `{"y":1}`, "result")
	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("unexpected kill on tool switch: %v", err)
	}
	if warn != "" {
		t.Fatalf("must not warn — tool switched; got: %s", warn)
	}
}

func TestLoopDetectorFromHistory_WarningSuffixDoesNotPoisonHash(t *testing.T) {
	// Regression (Phin memory_list loop): the anti-loop warning is appended to
	// the tool result before it is persisted (loop_execute.go). On the next turn
	// loopDetectorFromHistory re-reads that persisted content; because the warning
	// embeds the live consecutive count ("3 times" vs "4 times"), each result
	// would hash differently and loopKillThreshold could never be reached across
	// turns — the model loops forever, only ever re-warned. Stripping the warning
	// before hashing restores byte-identity with the live raw call so the kill
	// fires.
	const rawResult = `{"keys":[],"count":0}`
	var msgs []history.Message
	for i := 0; i < loopKillThreshold; i++ {
		id := fmt.Sprintf("m%d", i)
		content := rawResult
		// Mirror loop_execute.go: the warning is appended once the count crosses
		// the warn threshold, carrying the live count in its text.
		if n := i + 1; n >= loopWarnThreshold {
			content += fmt.Sprintf("\n\n[SYSTEM WARNING: You have called memory_list with the exact same arguments %d times consecutively. STOP doing this and try a different approach.]", n)
		}
		msgs = append(msgs,
			history.Message{Role: "assistant", ToolCalls: []history.ToolCall{
				{ID: id, Name: "memory_list", Arguments: `{"count":3}`},
			}},
			ranResult(id, content),
		)
	}
	ld := loopDetectorFromHistory(msgs)
	if got := ld.Len(); got != loopKillThreshold {
		t.Fatalf("expected %d seeded entries, got %d", loopKillThreshold, got)
	}
	if _, err := ld.Detect(); err == nil {
		t.Fatal("expected kill after loopKillThreshold identical calls; warning suffix poisoned the result hash")
	}
}

func TestStripLoopWarning(t *testing.T) {
	const raw = `{"keys":[],"count":0}`
	if got := stripLoopWarning(raw); got != raw {
		t.Fatalf("raw result must pass through unchanged; got %q", got)
	}
	warned := raw + "\n\n[SYSTEM WARNING: You have called memory_list with the exact same arguments 4 times consecutively. STOP doing this and try a different approach.]"
	if got := stripLoopWarning(warned); got != raw {
		t.Fatalf("warning suffix must be stripped; got %q", got)
	}
}

func TestStripLoopWarning_OnlyCutsTheTrailingWarning(t *testing.T) {
	const warning = "\n\n[SYSTEM WARNING: You have called t with the exact same arguments 3 times consecutively. STOP doing this and try a different approach.]"
	// A result that itself contains the marker (a log the tool returned).
	logResult := "line 1\n\n[SYSTEM WARNING: disk almost full]\nline 3"
	if got := stripLoopWarning(logResult); got != logResult {
		t.Fatalf("marker inside the result must not truncate it; got %q", got)
	}
	if got := stripLoopWarning(logResult + warning); got != logResult {
		t.Fatalf("only the appended warning must be cut; got %q", got)
	}
}

func TestStripLoopWarning_MatchesRealDetectOutput(t *testing.T) {
	// Drift guard: the strip marker must remove a warning Detect actually
	// emits, not just a hardcoded literal. If the warning format is reworded
	// so it no longer begins with loopWarnPrefix, this fails — catching the
	// silent regression a literal-only test would miss.
	ld := newLoopDetector()
	for range loopWarnThreshold {
		addTurn(ld, "tool1", `{"a":1}`, "same_result")
	}
	warn, err := ld.Detect()
	if err != nil {
		t.Fatalf("expected warn, got kill: %v", err)
	}
	if warn == "" {
		t.Fatal("expected a warning to guard against")
	}
	const raw = "raw result"
	persisted := raw + "\n\n" + warn // mirrors the append in loop_execute.go
	if got := stripLoopWarning(persisted); got != raw {
		t.Fatalf("real Detect warning not stripped — marker drifted from warning format; got %q", got)
	}
}

func BenchmarkLoopDetector_DetectNoLoop(b *testing.B) {
	ld := newLoopDetector()
	for i := 0; i < 10; i++ {
		addTurn(ld, fmt.Sprintf("tool%d", i), `{"q":"search"}`, fmt.Sprintf("result%d", i))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ld.Detect()
	}
}

// pollTool answers every call with the same pending result.
type pollTool struct{}

func (pollTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{Name: "poll", Description: "polls", Display: tools.DefaultDisplay("poll", "polls")}
}

func (pollTool) Execute(context.Context, string) (tools.Result, error) {
	return tools.Result{Text: "still running", Pending: true}, nil
}

func TestDetectLoops_PendingResultIsNotALoop(t *testing.T) {
	var turns []LLMResult
	for i := range loopKillThreshold + 2 {
		turns = append(turns, LLMResult{ToolCalls: []PendingToolCall{{ID: fmt.Sprintf("c%d", i), Name: "poll", ArgsJSON: `{"id":"x"}`}}})
	}
	turns = append(turns, LLMResult{Content: "finished"})
	loop, _ := setup(&scriptProvider{turns: turns}, pollTool{})

	resp, err := loop.RunIteration(context.Background(), "s1", "wait for it")
	if err != nil {
		t.Fatalf("polling a pending job was treated as a loop: %v", err)
	}
	if resp != "finished" {
		t.Fatalf("expected 'finished', got %q", resp)
	}
}

func TestLoopDetectorFromHistory_SkipsPendingResults(t *testing.T) {
	msgs := []history.Message{{Role: "user", Content: "wait for the job"}}
	for i := range loopKillThreshold + 1 {
		id := fmt.Sprintf("c%d", i)
		res := ranResult(id, "still running")
		res.Pending = true
		msgs = append(msgs,
			history.Message{Role: "assistant", ToolCalls: []history.ToolCall{{ID: id, Name: "check", Arguments: `{"id":"x"}`}}},
			res,
		)
	}
	ld := loopDetectorFromHistory(msgs)
	if n := ld.Len(); n != 0 {
		t.Fatalf("pending polls were seeded into the detector: %d", n)
	}
	if warn, err := turnDetect(ld, "check", `{"id":"x"}`, "still running"); warn != "" || err != nil {
		t.Fatalf("earlier pending polls counted after resume: warn=%q err=%v", warn, err)
	}
}

func TestDetectLoops_PendingMarkedInHistory(t *testing.T) {
	provider := &scriptProvider{turns: []LLMResult{
		{ToolCalls: []PendingToolCall{{ID: "c1", Name: "poll", ArgsJSON: `{}`}}},
		{Content: "ok"},
	}}
	loop, sm := setup(provider, pollTool{})
	if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
		t.Fatalf("RunIteration: %v", err)
	}
	msgs, _ := sm.History(context.Background(), "s1")
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == "c1" {
			if !m.Pending {
				t.Fatal("pending tool result was not marked in history")
			}
			return
		}
	}
	t.Fatal("tool result not found in history")
}
