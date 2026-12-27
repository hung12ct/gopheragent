package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// MatchMode selects how a tool-call trajectory is compared to expectations.
type MatchMode int

const (
	// MatchStrict requires the same calls in the same order with matching
	// args; any extra or missing call fails. All-or-nothing (score 0 or 1).
	MatchStrict MatchMode = iota
	// MatchInOrder requires the expected calls to appear as an ordered
	// subsequence of the actual calls; extra calls in between are allowed.
	// The relaxed default for CI gating (per Anthropic: don't mandate rigid
	// step sequences).
	MatchInOrder
	// MatchUnordered requires the same multiset of calls in any order, with
	// no extra calls.
	MatchUnordered
	// MatchSubset requires every expected call to appear somewhere, order
	// irrelevant, extra calls allowed.
	MatchSubset
	// MatchSuperset requires every actual call to match some expected entry —
	// the agent called nothing outside the expected set (but may call fewer).
	MatchSuperset
)

// String renders a MatchMode for reports and diagnostics.
func (m MatchMode) String() string {
	switch m {
	case MatchStrict:
		return "strict"
	case MatchInOrder:
		return "in_order"
	case MatchUnordered:
		return "unordered"
	case MatchSubset:
		return "subset"
	case MatchSuperset:
		return "superset"
	default:
		return "unknown"
	}
}

// acceptsAll reports whether the mode passes any run given n expected calls.
func (m MatchMode) acceptsAll(n int) bool {
	return n == 0 && (m == MatchInOrder || m == MatchSubset)
}

// ArgMatcher validates one tool call's argument JSON. It returns whether the
// args are acceptable plus a short reason used in failure diffs.
type ArgMatcher interface {
	MatchArgs(argsJSON string) (bool, string)
}

// argMatcherFunc adapts a closure to ArgMatcher.
type argMatcherFunc func(argsJSON string) (bool, string)

func (f argMatcherFunc) MatchArgs(argsJSON string) (bool, string) { return f(argsJSON) }

// AnyArgs accepts any arguments. It is also the default when ExpectedCall.Args
// is nil.
func AnyArgs() ArgMatcher {
	return argMatcherFunc(func(string) (bool, string) { return true, "" })
}

// ArgsExact matches when the call args equal wantJSON after canonicalization
// (parse both, deep-compare) so key order and whitespace do not matter.
// Integers compare exactly, however long. Falls back to raw string equality
// when wantJSON is not valid JSON.
func ArgsExact(wantJSON string) ArgMatcher {
	var want any
	wantOK := decodeArgs(wantJSON, &want) == nil
	return argMatcherFunc(func(argsJSON string) (bool, string) {
		if !wantOK {
			if argsJSON == wantJSON {
				return true, ""
			}
			return false, fmt.Sprintf("args %q != %q", argsJSON, wantJSON)
		}
		var got any
		if err := decodeArgs(argsJSON, &got); err != nil {
			return false, fmt.Sprintf("args not JSON: %q", argsJSON)
		}
		if equalJSON(got, want) {
			return true, ""
		}
		return false, fmt.Sprintf("args %s != %s", argsJSON, wantJSON)
	})
}

// ArgsSubset matches when every key in want is present in the call args with
// an equal value; extra keys in the call are ignored. A want that cannot be
// encoded as JSON matches nothing.
func ArgsSubset(want map[string]any) ArgMatcher {
	// Canonicalize wanted values through a JSON round-trip so numeric types
	// line up with what decoding the actual args produces.
	canon := make(map[string]any, len(want))
	b, wantErr := json.Marshal(want)
	if wantErr == nil {
		wantErr = decodeArgs(string(b), &canon)
	}
	return argMatcherFunc(func(argsJSON string) (bool, string) {
		if wantErr != nil {
			return false, fmt.Sprintf("expected args are not JSON: %v", wantErr)
		}
		var got map[string]any
		if err := decodeArgs(argsJSON, &got); err != nil {
			return false, fmt.Sprintf("args not an object: %q", argsJSON)
		}
		for k, wv := range canon {
			gv, ok := got[k]
			if !ok {
				return false, fmt.Sprintf("args missing key %q", k)
			}
			if !equalJSON(gv, wv) {
				return false, fmt.Sprintf("args[%q] = %v, want %v", k, gv, wv)
			}
		}
		return true, ""
	})
}

// decodeArgs decodes one JSON value, keeping numbers as written: as float64,
// two long IDs that differ in the last digits would be equal.
func decodeArgs(s string, out any) error {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("data after the JSON value")
	}
	return nil
}

// equalJSON compares two values decoded by decodeArgs.
func equalJSON(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, equalJSON)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, equalJSON)
	case json.Number:
		b, ok := b.(json.Number)
		return ok && equalNumbers(a, b)
	default:
		return a == b // string, bool or nil
	}
}

// equalNumbers compares integers by their digits, and by value as soon as one
// side is written with a fraction or an exponent (1, 1.0 and 1e0 are equal).
func equalNumbers(a, b json.Number) bool {
	if a == b {
		return true
	}
	if !strings.ContainsAny(string(a)+string(b), ".eE") {
		return false
	}
	fa, errA := a.Float64()
	fb, errB := b.Float64()
	return errA == nil && errB == nil && fa == fb
}

// ArgsRegex matches when the string value at top-level key matches pattern.
// It compiles once and panics on a bad pattern (like regexp.MustCompile).
func ArgsRegex(key, pattern string) ArgMatcher {
	re := regexp.MustCompile(pattern)
	return argMatcherFunc(func(argsJSON string) (bool, string) {
		var got map[string]any
		if err := json.Unmarshal([]byte(argsJSON), &got); err != nil {
			return false, fmt.Sprintf("args not an object: %q", argsJSON)
		}
		s, ok := got[key].(string)
		if !ok {
			return false, fmt.Sprintf("args[%q] is not a string", key)
		}
		if re.MatchString(s) {
			return true, ""
		}
		return false, fmt.Sprintf("args[%q]=%q does not match /%s/", key, s, pattern)
	})
}

// ExpectedCall is one entry in an expected trajectory. Args nil means AnyArgs.
type ExpectedCall struct {
	Name string
	Args ArgMatcher
}

func (e ExpectedCall) matches(a ToolCallRecord) bool {
	if a.Name != e.Name {
		return false
	}
	m := e.Args
	if m == nil {
		m = AnyArgs()
	}
	ok, _ := m.MatchArgs(a.ArgsJSON)
	return ok
}

// TrajectoryOptions tunes which recorded calls participate in matching.
type TrajectoryOptions struct {
	IncludeSubagents bool // match against Source != "" calls too
	IgnoreReused     bool // skip cache-hit (Reused) calls
}

// Trajectory returns a code-based grader over Transcript.ToolCalls using the
// given match mode. Score carries partial credit for subsequence/subset modes;
// Reason carries a positional or set diff on failure. In-order and subset with
// no expected calls would pass any run, so they grade with an error.
func Trajectory(mode MatchMode, calls []ExpectedCall, opts ...TrajectoryOptions) Grader {
	name := "trajectory:" + mode.String()
	var o TrajectoryOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return GraderFunc(name, func(_ context.Context, tr *Transcript) Grade {
		if mode.acceptsAll(len(calls)) {
			return checksNothing(name)
		}
		actual := filterCalls(tr.ToolCalls, o)
		pass, score, reason := matchTrajectory(mode, actual, calls)
		return Grade{Grader: name, Pass: pass, Score: score, Reason: reason}
	})
}

// filterCalls applies the subagent/reused options to the recorded calls.
func filterCalls(calls []ToolCallRecord, o TrajectoryOptions) []ToolCallRecord {
	out := make([]ToolCallRecord, 0, len(calls))
	for _, c := range calls {
		if c.Source != "" && !o.IncludeSubagents {
			continue
		}
		if c.Reused && o.IgnoreReused {
			continue
		}
		out = append(out, c)
	}
	return out
}

// matchTrajectory dispatches to the per-mode matcher and returns
// (pass, score, reason).
func matchTrajectory(mode MatchMode, actual []ToolCallRecord, expected []ExpectedCall) (bool, float64, string) {
	switch mode {
	case MatchStrict:
		return matchStrict(actual, expected)
	case MatchInOrder:
		return matchInOrder(actual, expected)
	case MatchUnordered:
		return matchUnordered(actual, expected)
	case MatchSubset:
		return matchSubset(actual, expected)
	case MatchSuperset:
		return matchSuperset(actual, expected)
	default:
		return false, 0, "unknown match mode"
	}
}

func matchStrict(actual []ToolCallRecord, expected []ExpectedCall) (bool, float64, string) {
	if len(actual) != len(expected) {
		return false, 0, fmt.Sprintf("got %d calls, want %d", len(actual), len(expected))
	}
	for i, e := range expected {
		if !e.matches(actual[i]) {
			return false, 0, fmt.Sprintf("step %d: got %s, want %s", i, actual[i].Name, e.Name)
		}
	}
	return true, 1, ""
}

func matchInOrder(actual []ToolCallRecord, expected []ExpectedCall) (bool, float64, string) {
	matched, missing := longestInOrder(actual, expected)
	return credit(matched, len(expected), func() string {
		return fmt.Sprintf("matched %d of %d expected in order; first unmatched: %s", matched, len(expected), expected[missing].Name)
	})
}

// longestInOrder returns how many expected calls can be matched in order (the
// longest common subsequence) and the index of the first one left out, or
// len(expected) when none is.
func longestInOrder(actual []ToolCallRecord, expected []ExpectedCall) (matched, missing int) {
	// best[i][j] is the answer for actual[i:] against expected[j:].
	best := make([][]int, len(actual)+1)
	cells := make([]int, (len(actual)+1)*(len(expected)+1))
	for i := range best {
		best[i], cells = cells[:len(expected)+1], cells[len(expected)+1:]
	}
	for i := len(actual) - 1; i >= 0; i-- {
		for j := len(expected) - 1; j >= 0; j-- {
			if expected[j].matches(actual[i]) {
				best[i][j] = 1 + best[i+1][j+1]
			} else {
				best[i][j] = max(best[i+1][j], best[i][j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(actual) && j < len(expected) {
		switch {
		case expected[j].matches(actual[i]):
			i, j = i+1, j+1
		case best[i+1][j] == best[i][j]:
			i++
		default:
			return best[0][0], j
		}
	}
	return best[0][0], j
}

func matchUnordered(actual []ToolCallRecord, expected []ExpectedCall) (bool, float64, string) {
	if len(actual) != len(expected) {
		return false, 0, fmt.Sprintf("got %d calls, want %d (unordered requires equal counts)", len(actual), len(expected))
	}
	return matchSet(actual, expected)
}

func matchSubset(actual []ToolCallRecord, expected []ExpectedCall) (bool, float64, string) {
	return matchSet(actual, expected)
}

// matchSet finds a maximum assignment of expected calls to distinct actual
// calls (order-free), so heterogeneous arg matchers on a repeated tool name
// cannot false-negative the way first-fit greedy would. Kuhn's bipartite
// matching; tool-call counts are tiny so the O(V*E) cost is negligible.
func matchSet(actual []ToolCallRecord, expected []ExpectedCall) (bool, float64, string) {
	assignedExp := make([]int, len(actual)) // actual index → expected index, -1 = free
	for i := range assignedExp {
		assignedExp[i] = -1
	}
	matchedExp := make([]bool, len(expected))
	for e := range expected {
		seen := make([]bool, len(actual))
		if augment(e, expected, actual, assignedExp, seen) {
			matchedExp[e] = true
		}
	}
	matched := 0
	missing := ""
	for e, ok := range matchedExp {
		if ok {
			matched++
		} else if missing == "" {
			missing = expected[e].Name
		}
	}
	return credit(matched, len(expected), func() string {
		return fmt.Sprintf("matched %d of %d expected; missing: %s", matched, len(expected), missing)
	})
}

// augment tries to match expected[e] via an augmenting path (Kuhn's DFS).
func augment(e int, expected []ExpectedCall, actual []ToolCallRecord, assignedExp []int, seen []bool) bool {
	for a := range actual {
		if seen[a] || !expected[e].matches(actual[a]) {
			continue
		}
		seen[a] = true
		if assignedExp[a] == -1 || augment(assignedExp[a], expected, actual, assignedExp, seen) {
			assignedExp[a] = e
			return true
		}
	}
	return false
}

func matchSuperset(actual []ToolCallRecord, expected []ExpectedCall) (bool, float64, string) {
	for i, a := range actual {
		ok := false
		for _, e := range expected {
			if e.matches(a) {
				ok = true
				break
			}
		}
		if !ok {
			return false, 0, fmt.Sprintf("step %d: unexpected call %s (outside expected set)", i, a.Name)
		}
	}
	return true, 1, ""
}

// credit builds a (pass, score, reason) result from matched/total counts.
// total==0 is a vacuous pass. reason is evaluated lazily only on failure.
func credit(matched, total int, reason func() string) (bool, float64, string) {
	if total == 0 {
		return true, 1, ""
	}
	if matched == total {
		return true, 1, ""
	}
	return false, float64(matched) / float64(total), strings.TrimSpace(reason())
}
