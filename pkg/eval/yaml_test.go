package eval

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/llm/llmfake"
)

const validSuiteYAML = `
suite:
  name: weather
  trials: 2
  concurrency: 2
  timeout: 30s
  pass_rate_threshold: 0.8
  tasks:
    - id: tokyo
      pass: { all_trials: true }
      input: "weather in Tokyo?"
      expect:
        tools:
          mode: in_order
          calls:
            - name: get_weather
              args_subset: { city: Tokyo }
        answer:
          contains: ["Tokyo"]
          regex: '\d+'
        no_error: true
    - id: multi
      turns:
        - input: "hi"
          expect:
            answer: { contains: ["hello"] }
        - input: "bye"
          expect:
            answer: { contains: ["goodbye"] }
`

func TestLoadSuiteValid(t *testing.T) {
	s, err := ParseSuiteBytes("test.yaml", []byte(validSuiteYAML), nil)
	if err != nil {
		t.Fatalf("ParseSuiteBytes: %v", err)
	}
	if s.Name != "weather" || s.Trials != 2 || s.Concurrency != 2 || s.PassRateThreshold != 0.8 {
		t.Fatalf("suite fields wrong: %+v", s)
	}
	if s.Timeout.String() != "30s" {
		t.Fatalf("timeout = %v", s.Timeout)
	}
	if len(s.Tasks) != 2 {
		t.Fatalf("expected 2 tasks")
	}
	if !s.Tasks[0].Policy.AllTrials {
		t.Fatalf("pass.all_trials not compiled")
	}
	// tokyo: trajectory + contains + regex + no_error = 4 graders.
	if got := len(s.Tasks[0].Turns[0].Graders); got != 4 {
		t.Fatalf("tokyo graders = %d, want 4", got)
	}
	if len(s.Tasks[1].Turns) != 2 {
		t.Fatalf("multi task should have 2 turns")
	}
}

func TestLoadSuiteCompiledGradersWork(t *testing.T) {
	s, err := ParseSuiteBytes("test.yaml", []byte(validSuiteYAML), nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tr := &Transcript{
		FinalAnswer:  "It is 21 in Tokyo.",
		TerminatedBy: "done",
		ToolCalls:    []ToolCallRecord{{Name: "get_weather", ArgsJSON: `{"city":"Tokyo"}`}},
	}
	for _, g := range s.Tasks[0].Turns[0].Graders {
		if grade := g.Grade(context.Background(), tr); !grade.Pass {
			t.Fatalf("compiled grader %s failed: %s", g.Name(), grade.Reason)
		}
	}
}

func TestLoadSuiteValidationAggregates(t *testing.T) {
	bad := `
suite:
  name: ""
  pass_rate_threshold: 2
  timeout: "notaduration"
  tasks:
    - id: ""
      input: "x"
      expect:
        tools: { mode: sideways, calls: [{ name: "" }] }
        answer: { regex: "[" }
    - id: dup
      input: "y"
      expect: { answer: { contains: ["z"] } }
    - id: dup
      input: "w"
      expect: { answer: { contains: ["q"] } }
`
	_, err := ParseSuiteBytes("bad.yaml", []byte(bad), nil)
	if err == nil {
		t.Fatalf("expected validation error")
	}
	ve, ok := err.(*SuiteValidationError)
	if !ok {
		t.Fatalf("wrong error type: %T", err)
	}
	joined := strings.Join(ve.Issues, "\n")
	for _, want := range []string{"suite.name", "pass_rate_threshold", "timeout", ".id is required", "mode", "does not compile", "duplicated"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing issue %q in:\n%s", want, joined)
		}
	}
}

func TestLoadSuiteJudgeNeedsProvider(t *testing.T) {
	y := `
suite:
  name: s
  tasks:
    - id: j
      input: "x"
      expect:
        judge: { rubric: "must be good" }
`
	if _, err := ParseSuiteBytes("j.yaml", []byte(y), nil); err == nil {
		t.Fatalf("judge without provider should fail validation")
	}
	s, err := ParseSuiteBytes("j.yaml", []byte(y), &llmfake.ScriptedProvider{})
	if err != nil {
		t.Fatalf("judge with provider should compile: %v", err)
	}
	if len(s.Tasks[0].Turns[0].Graders) != 1 {
		t.Fatalf("expected a judge grader")
	}
}

func TestLoadSuiteRefusesChecksThatCannotFail(t *testing.T) {
	cases := []struct{ name, task, want string }{
		{"misspelt field", `expect: { anser: { contains: ["x"] } }`, "anser"},
		{"no expect", `trials: 1`, "nothing is expected"},
		{"empty expect", `expect: {}`, "expect is empty"},
		{"empty answer", `expect: { answer: {} }`, "answer is empty"},
		{"blank contains", `expect: { answer: { contains: [""] } }`, "contains[0] is blank"},
		{"blank rubric", `expect: { judge: { rubrics: ["ok", " "] } }`, "rubrics[1] is blank"},
		{"in_order without calls", `expect: { tools: { mode: in_order } }`, "calls is empty"},
		{"subset without calls", `expect: { tools: { mode: subset, calls: [] } }`, "calls is empty"},
		{"two matchers", `expect: { tools: { mode: strict, calls: [{ name: t, args_exact: "{}", args_subset: { a: 1 } }] } }`, "only one of args_exact"},
		{"min_score range", "pass: { min_score: 80 }", "min_score"},
		{"negative timeout", "timeout: -5s", "timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y := "suite:\n  name: s\n  tasks:\n    - id: a\n      input: x\n      " + tc.task + "\n"
			_, err := ParseSuiteBytes("c.yaml", []byte(y), &llmfake.ScriptedProvider{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	noTools := "suite:\n  name: s\n  tasks:\n    - id: a\n      input: x\n      expect: { tools: { mode: superset } }\n"
	if _, err := ParseSuiteBytes("n.yaml", []byte(noTools), nil); err != nil {
		t.Fatalf("superset without calls (no tool may run) should load: %v", err)
	}
	if _, err := ParseSuiteBytes("d.yaml", []byte(noTools+"---\nsuite: {}\n"), nil); err == nil {
		t.Fatal("a second YAML document should be refused")
	}
	var ve *SuiteValidationError
	if _, err := ParseSuiteBytes("e.yaml", nil, nil); !errors.As(err, &ve) {
		t.Fatalf("empty file: err = %v, want a validation error", err)
	}
}

func TestLoadSuiteFailsWith(t *testing.T) {
	y := "suite:\n  name: s\n  tasks:\n    - id: a\n      input: x\n      expect: { fails_with: \"budget\"%s }\n"
	s, err := ParseSuiteBytes("f.yaml", fmt.Appendf(nil, y, ""), nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	g := s.Tasks[0].Turns[0].Graders[0].Grade(context.Background(), &Transcript{Err: errors.New("budget spent")})
	if !g.Pass || !g.AcceptsError {
		t.Fatalf("grade = %+v", g)
	}
	if _, err := ParseSuiteBytes("f.yaml", fmt.Appendf(nil, y, ", no_error: true"), nil); err == nil {
		t.Fatal("no_error with fails_with should fail validation")
	}
}

func TestLoadSuiteShorthandXorTurns(t *testing.T) {
	y := `
suite:
  name: s
  tasks:
    - id: both
      input: "x"
      turns:
        - input: "y"
`
	if _, err := ParseSuiteBytes("b.yaml", []byte(y), nil); err == nil {
		t.Fatalf("input+turns together should fail validation")
	}
}
