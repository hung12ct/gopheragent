package eval

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/llm/llmfake"
)

// fixed returns a grader with a constant grade.
func fixed(g Grade) Grader {
	return GraderFunc("fixed", func(context.Context, *Transcript) Grade { return g })
}

var (
	gPass    = Grade{Pass: true, Score: 1}
	gFail    = Grade{Reason: "wrong"}
	gUnknown = Grade{Unknown: true}
	gErr     = Grade{Err: errors.New("judge down")}
	gAccepts = Grade{Pass: true, Score: 1, AcceptsError: true}
)

func TestTurnOutcome(t *testing.T) {
	runErr := errors.New("401")
	half := Grade{Pass: false, Score: 0.5}
	cases := []struct {
		name   string
		grades []Grade
		runErr error
		policy PassPolicy
		want   Outcome
	}{
		{"no grades", nil, nil, PassPolicy{}, ""},
		{"pass", []Grade{gPass}, nil, PassPolicy{}, OutcomePassed},
		{"fail", []Grade{gPass, gFail}, nil, PassPolicy{}, OutcomeFailed},
		{"unknown leaves it to the others", []Grade{gUnknown, gPass}, nil, PassPolicy{}, OutcomePassed},
		{"only unknown", []Grade{gUnknown}, nil, PassPolicy{}, OutcomeInconclusive},
		{"grader error", []Grade{gPass, gErr}, nil, PassPolicy{}, OutcomeError},
		{"failure stands beside an error", []Grade{gErr, gFail}, nil, PassPolicy{}, OutcomeFailed},
		{"min score met", []Grade{gPass, half}, nil, PassPolicy{MinScore: 0.7}, OutcomePassed},
		{"min score missed", []Grade{gPass, half}, nil, PassPolicy{MinScore: 0.8}, OutcomeFailed},
		{"min score lacks a score", []Grade{half, gErr}, nil, PassPolicy{MinScore: 0.8}, OutcomeError},
		{"min score only unknown", []Grade{gUnknown}, nil, PassPolicy{MinScore: 0.8}, OutcomeInconclusive},
		{"failed run ungraded", nil, runErr, PassPolicy{}, OutcomeError},
		{"failed run, passing grades", []Grade{gPass}, runErr, PassPolicy{}, OutcomeError},
		{"failed run, failing grade", []Grade{gFail}, runErr, PassPolicy{}, OutcomeFailed},
		{"failed run accepted", []Grade{gAccepts, gPass}, runErr, PassPolicy{}, OutcomePassed},
		{"failed run accepted, other fails", []Grade{gAccepts, gFail}, runErr, PassPolicy{}, OutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := turnOutcome(tc.grades, &Transcript{Err: tc.runErr}, tc.policy); got != tc.want {
				t.Fatalf("outcome = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTrialOutcome(t *testing.T) {
	cases := []struct {
		name    string
		turns   []Outcome
		harness string
		want    Outcome
	}{
		{"nothing graded", []Outcome{"", ""}, "", OutcomeInconclusive},
		{"ungraded turn has no say", []Outcome{"", OutcomePassed}, "", OutcomePassed},
		{"undecided turn", []Outcome{OutcomePassed, OutcomeInconclusive}, "", OutcomeInconclusive},
		{"harness error", []Outcome{OutcomePassed}, "missing turn", OutcomeError},
		{"failure stands", []Outcome{OutcomeFailed, OutcomeError}, "missing turn", OutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := TrialReport{Error: tc.harness}
			for _, o := range tc.turns {
				tr.Turns = append(tr.Turns, TurnReport{Outcome: o})
			}
			tr.settle()
			if tr.Outcome != tc.want || tr.Pass != (tc.want == OutcomePassed) {
				t.Fatalf("outcome = %q pass=%v, want %q", tr.Outcome, tr.Pass, tc.want)
			}
		})
	}
}

func TestTaskOutcome(t *testing.T) {
	p, f, e, u := OutcomePassed, OutcomeFailed, OutcomeError, OutcomeInconclusive
	cases := []struct {
		trials       []Outcome
		anyOf, allOf Outcome
	}{
		{[]Outcome{p, p}, p, p},
		{[]Outcome{p, f}, p, f},
		{[]Outcome{p, u}, p, u},
		{[]Outcome{p, e}, p, e},
		{[]Outcome{u, e}, e, e},
		{[]Outcome{f, e, u}, f, f},
		{[]Outcome{u, u}, u, u},
	}
	for _, tc := range cases {
		var trials []TrialReport
		for _, o := range tc.trials {
			trials = append(trials, TrialReport{Outcome: o, Pass: o == p})
		}
		if got := aggregateTask(Task{}, trials).Outcome; got != tc.anyOf {
			t.Errorf("pass@k %v = %q, want %q", tc.trials, got, tc.anyOf)
		}
		if got := aggregateTask(Task{Policy: PassPolicy{AllTrials: true}}, trials).Outcome; got != tc.allOf {
			t.Errorf("pass^k %v = %q, want %q", tc.trials, got, tc.allOf)
		}
	}
}

func TestCombinatorsKeepErrorsAndUnknowns(t *testing.T) {
	cases := []struct {
		name string
		g    Grader
		want Outcome
	}{
		{"all unknown", All(fixed(gUnknown)), OutcomeInconclusive},
		{"all empty", All(), OutcomeInconclusive},
		{"all pass+unknown", All(fixed(gPass), fixed(gUnknown)), OutcomePassed},
		{"all pass+error", All(fixed(gPass), fixed(gErr)), OutcomeError},
		{"all error+fail", All(fixed(gErr), fixed(gFail)), OutcomeFailed},
		{"any unknown", Any(fixed(gUnknown)), OutcomeInconclusive},
		{"any error+pass", Any(fixed(gErr), fixed(gPass)), OutcomePassed},
		{"any error", Any(fixed(gErr), fixed(gUnknown)), OutcomeError},
		{"any error+fail", Any(fixed(gErr), fixed(gFail)), OutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := safeGrade(context.Background(), tc.g, &Transcript{})
			if got := gradesOutcome([]Grade{g}, PassPolicy{}); got != tc.want {
				t.Fatalf("outcome = %q, want %q (%+v)", got, tc.want, g)
			}
		})
	}
}

func TestRunSuiteFailedRunNeedsAnExpectation(t *testing.T) {
	failing := loopFactory(llmfake.Turn{Err: errors.New("401 invalid key")})
	cases := []struct {
		name    string
		graders []Grader
		want    Outcome
	}{
		{"no graders", nil, OutcomeError},
		{"only absence", []Grader{NoHITL(), Trajectory(MatchSuperset, nil)}, OutcomeError},
		{"no_error", []Grader{NoError()}, OutcomeFailed},
		{"expected", []Grader{FailsWith("401"), NoHITL()}, OutcomePassed},
		{"expected inside all", []Grader{All(FailsWith("401"), NoHITL())}, OutcomePassed},
		{"other error expected", []Grader{FailsWith("429")}, OutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := (&Runner{NewTarget: failing}).RunSuite(context.Background(),
				Suite{Name: "s", Tasks: []Task{SingleTurn("t", "go", tc.graders...)}})
			if err != nil {
				t.Fatalf("RunSuite: %v", err)
			}
			if got := rep.Tasks[0].Outcome; got != tc.want {
				t.Fatalf("outcome = %q, want %q: %+v", got, tc.want, rep.Tasks[0])
			}
		})
	}
	if g := FailsWith("").Grade(context.Background(), &Transcript{}); g.Pass {
		t.Fatal("FailsWith should fail when the run went well")
	}
}

func TestRunSuiteBrokenJudgeIsAnError(t *testing.T) {
	judge := &Judge{Rubric: "r", Provider: &llmfake.ScriptedProvider{DefaultTurn: llmfake.Turn{Err: errors.New("401 judge key")}}}
	rep, err := (&Runner{NewTarget: loopFactory(llmfake.Turn{Content: "x"})}).RunSuite(context.Background(),
		Suite{Name: "s", PassRateThreshold: 0.5, Tasks: []Task{SingleTurn("t", "go", judge)}})
	if err != nil {
		t.Fatalf("RunSuite: %v", err)
	}
	if rep.Tasks[0].Outcome != OutcomeError || !rep.Summary.BelowThreshold {
		t.Fatalf("task = %q, below threshold = %v", rep.Tasks[0].Outcome, rep.Summary.BelowThreshold)
	}
	var buf bytes.Buffer
	if err := WriteJSON(&buf, rep); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if !strings.Contains(buf.String(), "401 judge key") {
		t.Fatalf("JSON report lacks the grader's error:\n%s", buf.String())
	}
}

// sleeper is a Target whose every turn takes d, or ends with its context.
type sleeper struct{ d time.Duration }

func (s sleeper) Run(ctx context.Context, _ string, _ history.Message) iter.Seq[agent.StreamEvent] {
	return func(yield func(agent.StreamEvent) bool) {
		select {
		case <-time.After(s.d):
			yield(agent.Event(agent.ContentEvent{Text: "ok"}))
		case <-ctx.Done():
			yield(agent.Event(agent.ErrorEvent{Err: ctx.Err()}))
		}
	}
}

func TestRunSuiteTimeoutIsTheAgentsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slowJudge := GraderFunc("slow", func(ctx context.Context, _ *Transcript) Grade {
			select {
			case <-time.After(20 * time.Second):
				return Grade{Pass: true, Score: 1}
			case <-ctx.Done():
				return Grade{Err: ctx.Err()}
			}
		})
		turn := Turn{Input: history.Message{Content: "q"}, Graders: []Grader{slowJudge}}
		run := func(d time.Duration, g Grader) TaskReport {
			turn.Graders = []Grader{g}
			r := &Runner{NewTarget: func(context.Context, string, int) (Target, error) { return sleeper{d}, nil }}
			rep, err := r.RunSuite(t.Context(), Suite{Name: "s", Timeout: 30 * time.Second,
				Tasks: []Task{{ID: "t", Turns: []Turn{turn, turn}}}})
			if err != nil {
				t.Fatalf("RunSuite: %v", err)
			}
			return rep.Tasks[0]
		}
		// 28 s of agent and 40 s of judge under a 30 s timeout.
		if got := run(14*time.Second, slowJudge); got.Outcome != OutcomePassed {
			t.Fatalf("outcome = %q: %v", got.Outcome, problems(got))
		}
		// The agent runs out in turn 0: turn 1 is not run on a dead context.
		got := run(time.Minute, slowJudge)
		if got.Outcome != OutcomeError || len(got.Trials[0].Turns) != 1 || !strings.Contains(got.Trials[0].Error, "before turn 1") {
			t.Fatalf("outcome = %q, trial = %+v", got.Outcome, got.Trials[0])
		}
		// A judge that hangs is cut off.
		hang := GraderFunc("hang", func(ctx context.Context, _ *Transcript) Grade {
			<-ctx.Done()
			return Grade{Err: ctx.Err()}
		})
		if got := run(time.Second, hang); got.Outcome != OutcomeError {
			t.Fatalf("outcome = %q", got.Outcome)
		}
	})
}

func TestSummarizeAllInconclusiveIsBelowThreshold(t *testing.T) {
	sum := summarize([]TaskReport{{Outcome: OutcomeInconclusive}}, 0.1, 0)
	if sum.PassRate != 0 || !sum.BelowThreshold {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestRunSuiteUngradedTaskIsInconclusive(t *testing.T) {
	rep, err := (&Runner{NewTarget: loopFactory(llmfake.Turn{Content: "x"})}).RunSuite(context.Background(),
		Suite{Name: "s", Tasks: []Task{{ID: "t", Turns: []Turn{{Input: history.Message{Content: "hi"}}}}}})
	if err != nil {
		t.Fatalf("RunSuite: %v", err)
	}
	if rep.Tasks[0].Outcome != OutcomeInconclusive {
		t.Fatalf("outcome = %q", rep.Tasks[0].Outcome)
	}
}
