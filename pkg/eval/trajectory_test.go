package eval

import (
	"context"
	"strings"
	"testing"
)

func calls(names ...string) []ToolCallRecord {
	out := make([]ToolCallRecord, len(names))
	for i, n := range names {
		out[i] = ToolCallRecord{ID: n, Name: n}
	}
	return out
}

func exp(names ...string) []ExpectedCall {
	out := make([]ExpectedCall, len(names))
	for i, n := range names {
		out[i] = ExpectedCall{Name: n}
	}
	return out
}

func TestTrajectoryModes(t *testing.T) {
	cases := []struct {
		name     string
		mode     MatchMode
		actual   []ToolCallRecord
		expected []ExpectedCall
		wantPass bool
	}{
		{"strict match", MatchStrict, calls("a", "b"), exp("a", "b"), true},
		{"strict order violation", MatchStrict, calls("b", "a"), exp("a", "b"), false},
		{"strict extra", MatchStrict, calls("a", "b", "c"), exp("a", "b"), false},
		{"strict missing", MatchStrict, calls("a"), exp("a", "b"), false},

		{"in_order subsequence", MatchInOrder, calls("a", "x", "b"), exp("a", "b"), true},
		{"in_order wrong order", MatchInOrder, calls("b", "a"), exp("a", "b"), false},
		{"in_order missing", MatchInOrder, calls("a", "x"), exp("a", "b"), false},

		{"unordered match", MatchUnordered, calls("b", "a"), exp("a", "b"), true},
		{"unordered extra fails", MatchUnordered, calls("a", "b", "c"), exp("a", "b"), false},
		{"unordered missing fails", MatchUnordered, calls("a"), exp("a", "b"), false},

		{"subset present", MatchSubset, calls("x", "a", "y", "b"), exp("a", "b"), true},
		{"subset missing", MatchSubset, calls("a", "x"), exp("a", "b"), false},

		{"superset within set", MatchSuperset, calls("a"), exp("a", "b"), true},
		{"superset outside set", MatchSuperset, calls("a", "z"), exp("a", "b"), false},
		{"superset empty actual", MatchSuperset, calls(), exp("a"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := Trajectory(tc.mode, tc.expected)
			grade := g.Grade(context.Background(), &Transcript{ToolCalls: tc.actual})
			if grade.Pass != tc.wantPass {
				t.Fatalf("mode=%s pass=%v want=%v reason=%q", tc.mode, grade.Pass, tc.wantPass, grade.Reason)
			}
		})
	}
}

func TestGradersWithNothingToCheck(t *testing.T) {
	judge := &Judge{Provider: verdictProvider(vpass()), Rubrics: []string{""}}
	for _, g := range []Grader{
		Contains(), Contains(""), ContainsFold(""), judge,
		Trajectory(MatchInOrder, nil), Trajectory(MatchSubset, nil),
	} {
		if grade := g.Grade(context.Background(), &Transcript{}); grade.Err == nil {
			t.Errorf("%s: grade = %+v, want an error", g.Name(), grade)
		}
	}
	// No expected calls is a real check in the other modes: no tool may run.
	for _, mode := range []MatchMode{MatchStrict, MatchUnordered, MatchSuperset} {
		g := Trajectory(mode, nil)
		if !g.Grade(context.Background(), &Transcript{}).Pass || g.Grade(context.Background(), &Transcript{ToolCalls: calls("a")}).Pass {
			t.Errorf("%s with no calls should pass only a run without calls", mode)
		}
	}
}

func TestTrajectoryPartialCredit(t *testing.T) {
	g := Trajectory(MatchSubset, exp("a", "b", "c", "d"))
	grade := g.Grade(context.Background(), &Transcript{ToolCalls: calls("a", "b")})
	if grade.Pass {
		t.Fatalf("should not pass with 2 of 4")
	}
	if grade.Score != 0.5 {
		t.Fatalf("partial credit = %v, want 0.5", grade.Score)
	}
}

func TestTrajectoryInOrderPartialCredit(t *testing.T) {
	cases := []struct {
		name      string
		actual    []ToolCallRecord
		wantScore float64
		wantFirst string
	}{
		{"first missing", calls("x", "b", "c"), 2.0 / 3, "unmatched: a"},
		{"middle missing", calls("a", "c"), 2.0 / 3, "unmatched: b"},
		{"last missing", calls("a", "b"), 2.0 / 3, "unmatched: c"},
		{"late first call", calls("b", "c", "a"), 2.0 / 3, "unmatched: a"},
		{"no calls", nil, 0, "unmatched: a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := Trajectory(MatchInOrder, exp("a", "b", "c")).Grade(context.Background(), &Transcript{ToolCalls: tc.actual})
			if g.Pass || g.Score != tc.wantScore || !strings.Contains(g.Reason, tc.wantFirst) {
				t.Fatalf("grade = %+v, want score %v and %q", g, tc.wantScore, tc.wantFirst)
			}
		})
	}
}

func TestTrajectoryArgMatchers(t *testing.T) {
	ctx := context.Background()
	tc := []ToolCallRecord{{Name: "get_weather", ArgsJSON: `{"city":"Tokyo","unit":"c"}`}}

	sub := Trajectory(MatchStrict, []ExpectedCall{{Name: "get_weather", Args: ArgsSubset(map[string]any{"city": "Tokyo"})}})
	if grade := sub.Grade(ctx, &Transcript{ToolCalls: tc}); !grade.Pass {
		t.Fatalf("ArgsSubset should match: %q", grade.Reason)
	}
	subMiss := Trajectory(MatchStrict, []ExpectedCall{{Name: "get_weather", Args: ArgsSubset(map[string]any{"city": "Osaka"})}})
	if grade := subMiss.Grade(ctx, &Transcript{ToolCalls: tc}); grade.Pass {
		t.Fatalf("ArgsSubset should not match wrong city")
	}
	exact := Trajectory(MatchStrict, []ExpectedCall{{Name: "get_weather", Args: ArgsExact(`{"unit":"c","city":"Tokyo"}`)}})
	if grade := exact.Grade(ctx, &Transcript{ToolCalls: tc}); !grade.Pass {
		t.Fatalf("ArgsExact should match regardless of key order: %q", grade.Reason)
	}
	rex := Trajectory(MatchStrict, []ExpectedCall{{Name: "get_weather", Args: ArgsRegex("city", "^Tok")}})
	if grade := rex.Grade(ctx, &Transcript{ToolCalls: tc}); !grade.Pass {
		t.Fatalf("ArgsRegex should match: %q", grade.Reason)
	}
}

func TestArgMatcherValues(t *testing.T) {
	cases := []struct {
		name string
		m    ArgMatcher
		args string
		want bool
	}{
		{"exact long ids differ", ArgsExact(`{"id":9007199254740993}`), `{"id":9007199254740992}`, false},
		{"exact long ids equal", ArgsExact(`{"id":9007199254740993}`), `{"id": 9007199254740993}`, true},
		{"exact number forms", ArgsExact(`{"n":[1,20]}`), `{"n":[1.0,2e1]}`, true},
		{"exact type differs", ArgsExact(`{"n":1}`), `{"n":"1"}`, false},
		{"exact null", ArgsExact(`{"n":null}`), `{"n":null}`, true},
		{"exact missing key", ArgsExact(`{"n":null}`), `{"m":null}`, false},
		{"exact trailing data", ArgsExact(`{"n":1}`), `{"n":1}{"n":2}`, false},
		{"subset long ids differ", ArgsSubset(map[string]any{"id": int64(9007199254740993)}), `{"id":9007199254740992}`, false},
		{"subset go number", ArgsSubset(map[string]any{"n": 5}), `{"n":5.0,"x":1}`, true},
		{"subset nested", ArgsSubset(map[string]any{"o": map[string]any{"a": []int{1}}}), `{"o":{"a":[1]}}`, true},
		{"subset not encodable", ArgsSubset(map[string]any{"c": make(chan int)}), `{}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, reason := tc.m.MatchArgs(tc.args); got != tc.want {
				t.Fatalf("match = %v, want %v (%s)", got, tc.want, reason)
			}
		})
	}
}

func TestTrajectoryHeterogeneousMatchersOnDuplicateTool(t *testing.T) {
	// Greedy first-fit would let AnyArgs consume search{q:x}, stranding the
	// ArgsSubset{q:x} matcher; bipartite matching finds the valid assignment.
	actual := []ToolCallRecord{
		{Name: "search", ArgsJSON: `{"q":"x"}`},
		{Name: "search", ArgsJSON: `{"q":"y"}`},
	}
	expected := []ExpectedCall{
		{Name: "search", Args: AnyArgs()},
		{Name: "search", Args: ArgsSubset(map[string]any{"q": "x"})},
	}
	for _, mode := range []MatchMode{MatchUnordered, MatchSubset} {
		g := Trajectory(mode, expected)
		if grade := g.Grade(context.Background(), &Transcript{ToolCalls: actual}); !grade.Pass {
			t.Fatalf("%s: bipartite match should find valid assignment: %s", mode, grade.Reason)
		}
	}
}

func TestTrajectoryOptions(t *testing.T) {
	ctx := context.Background()
	recs := []ToolCallRecord{
		{Name: "top", ID: "1"},
		{Name: "sub", ID: "2", Source: "subagent:w"},
		{Name: "cached", ID: "3", Reused: true},
	}
	// Default: only "top" and "cached" (sub excluded), so superset over {top,cached} passes.
	g := Trajectory(MatchUnordered, exp("top", "cached"))
	if grade := g.Grade(ctx, &Transcript{ToolCalls: recs}); !grade.Pass {
		t.Fatalf("default filtering failed: %q", grade.Reason)
	}
	// IgnoreReused drops "cached", leaving only "top".
	g = Trajectory(MatchUnordered, exp("top"), TrajectoryOptions{IgnoreReused: true})
	if grade := g.Grade(ctx, &Transcript{ToolCalls: recs}); !grade.Pass {
		t.Fatalf("IgnoreReused filtering failed: %q", grade.Reason)
	}
	// IncludeSubagents brings "sub" into scope.
	g = Trajectory(MatchSubset, exp("sub"), TrajectoryOptions{IncludeSubagents: true})
	if grade := g.Grade(ctx, &Transcript{ToolCalls: recs}); !grade.Pass {
		t.Fatalf("IncludeSubagents failed: %q", grade.Reason)
	}
}
