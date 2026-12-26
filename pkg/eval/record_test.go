package eval

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
)

func TestTranscriptsRoundTrip(t *testing.T) {
	ts := []*Transcript{
		{TaskID: "a", Trial: 1, TurnIndex: 0, FinalAnswer: "hello", TerminatedBy: "done",
			ToolCalls: []ToolCallRecord{{ID: "c1", Name: "t", ArgsJSON: `{}`, Result: "r"}}},
		{TaskID: "a", Trial: 1, TurnIndex: 1, FinalAnswer: "bye", TerminatedBy: "error", ErrMessage: "boom"},
	}
	var buf bytes.Buffer
	if err := WriteTranscripts(&buf, ts); err != nil {
		t.Fatalf("write: %v", err)
	}
	back, err := ReadTranscripts(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(back) != 2 || back[0].FinalAnswer != "hello" || back[0].ToolCalls[0].Result != "r" {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
	if back[1].Err == nil || back[1].Err.Error() != "boom" {
		t.Fatalf("Err not reconstructed from ErrMessage: %+v", back[1])
	}
}

func TestGradeRecordedMatchesLive(t *testing.T) {
	// Re-grading stored transcripts should reproduce a live verdict.
	ts := []*Transcript{
		{TaskID: "greet", Trial: 1, TurnIndex: 0, Input: history.Message{Content: "hi"}, FinalAnswer: "hello Alice", TerminatedBy: "done", Latency: time.Second},
	}
	suite := Suite{Name: "s", Tasks: []Task{SingleTurn("greet", "hi", Contains("Alice"))}}
	rep, err := GradeRecorded(context.Background(), suite, ts)
	if err != nil {
		t.Fatalf("GradeRecorded: %v", err)
	}
	if !rep.Tasks[0].Pass {
		t.Fatalf("expected pass: %+v", rep.Tasks[0])
	}
	// A tightened grader should now fail against the same transcript.
	suite.Tasks[0] = SingleTurn("greet", "hi", Contains("Bob"))
	rep, _ = GradeRecorded(context.Background(), suite, ts)
	if rep.Tasks[0].Pass {
		t.Fatalf("tightened grader should fail on replay")
	}
}

func TestGradeRecordedMultiTurn(t *testing.T) {
	ts := []*Transcript{
		{TaskID: "conv", Trial: 1, TurnIndex: 1, FinalAnswer: "second", TerminatedBy: "done"},
		{TaskID: "conv", Trial: 1, TurnIndex: 0, FinalAnswer: "first", TerminatedBy: "done"},
	}
	suite := Suite{Name: "s", Tasks: []Task{{ID: "conv", Turns: []Turn{
		{Graders: []Grader{Contains("first")}},
		{Graders: []Grader{Contains("second")}},
	}}}}
	rep, err := GradeRecorded(context.Background(), suite, ts)
	if err != nil {
		t.Fatalf("GradeRecorded: %v", err)
	}
	if !rep.Tasks[0].Pass || len(rep.Tasks[0].Trials[0].Turns) != 2 {
		t.Fatalf("multi-turn regrade wrong: %+v", rep.Tasks[0])
	}
}

func TestGradeRecordedReportsGaps(t *testing.T) {
	turn := func(trial, idx int, input, answer string) *Transcript {
		return &Transcript{TaskID: "conv", Trial: trial, TurnIndex: idx, TerminatedBy: "done",
			Input: history.Message{Role: "user", Content: input}, FinalAnswer: answer}
	}
	first, second := turn(1, 0, "a", "first"), turn(1, 1, "b", "second")
	cases := []struct {
		name   string
		trials int
		ts     []*Transcript
		want   Outcome
		reason string
	}{
		{"complete", 1, []*Transcript{second, first}, OutcomePassed, ""},
		{"last turn cut", 1, []*Transcript{first}, OutcomeError, "turn 1 was not recorded"},
		{"first turn missing", 1, []*Transcript{second}, OutcomeError, "turn 0 was not recorded"},
		{"nothing recorded", 1, nil, OutcomeError, "no transcript recorded"},
		{"trial missing", 2, []*Transcript{first, second}, OutcomeError, "trial 2: no transcript recorded"},
		{"turn twice", 1, []*Transcript{first, first, second}, OutcomeError, "turn 0 was recorded twice"},
		{"turn not in suite", 1, []*Transcript{first, second, turn(1, 7, "c", "x")}, OutcomeError, "recorded turn 7 is not in the suite"},
		{"other input", 1, []*Transcript{turn(1, 0, "z", "first"), second}, OutcomeError, "turn 0 was recorded with another input"},
		{"wrong answer stands", 1, []*Transcript{turn(1, 0, "a", "nope")}, OutcomeFailed, "turn 1 was not recorded"},
		{"extra trial", 1, []*Transcript{first, second, turn(2, 0, "a", "nope"), turn(2, 1, "b", "second")}, OutcomeFailed, "trial 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			suite := Suite{Name: "s", Trials: tc.trials, Tasks: []Task{{ID: "conv", Policy: PassPolicy{AllTrials: true}, Turns: []Turn{
				{Input: history.Message{Content: "a"}, Graders: []Grader{Contains("first")}},
				{Input: history.Message{Content: "b"}, Graders: []Grader{Contains("second")}},
			}}}}
			rep, err := GradeRecorded(context.Background(), suite, tc.ts)
			if err != nil {
				t.Fatalf("GradeRecorded: %v", err)
			}
			why := strings.Join(problems(rep.Tasks[0]), "\n")
			if rep.Tasks[0].Outcome != tc.want || !strings.Contains(why, tc.reason) {
				t.Fatalf("outcome = %q, want %q; problems:\n%s", rep.Tasks[0].Outcome, tc.want, why)
			}
		})
	}
}

func TestSuiteRefusesAmbiguousTasks(t *testing.T) {
	cases := map[string][]Task{
		"used twice": {SingleTurn("a", "1"), SingleTurn("a", "2")},
		"no ID":      {SingleTurn("", "1")},
		"no turns":   {{ID: "a"}},
	}
	for want, tasks := range cases {
		s := Suite{Name: "s", Tasks: tasks}
		if _, err := (&Runner{NewTarget: loopFactory()}).RunSuite(context.Background(), s); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("RunSuite: err = %v, want %q", err, want)
		}
		if _, err := GradeRecorded(context.Background(), s, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("GradeRecorded: err = %v, want %q", err, want)
		}
	}
}

func TestTaskFromHistory(t *testing.T) {
	msgs := []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "weather in Tokyo?"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{Name: "get_weather", Arguments: `{"city":"Tokyo"}`}}},
		{Role: "tool", Content: `{"temp_c":21}`},
		{Role: "assistant", Content: "It is 21° in Tokyo."},
	}
	task := TaskFromHistory("golden", msgs)
	if len(task.Turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(task.Turns))
	}
	if len(task.Turns[0].Graders) != 2 {
		t.Fatalf("expected trajectory + contains graders, got %d", len(task.Turns[0].Graders))
	}
	// The generated graders should pass against a transcript matching the source.
	tr := &Transcript{
		FinalAnswer: "It is 21° in Tokyo.",
		ToolCalls:   []ToolCallRecord{{Name: "get_weather", ArgsJSON: `{"city":"Tokyo"}`}},
	}
	for _, g := range task.Turns[0].Graders {
		if grade := g.Grade(context.Background(), tr); !grade.Pass {
			t.Fatalf("generated grader %s failed on source transcript: %s", g.Name(), grade.Reason)
		}
	}
}
