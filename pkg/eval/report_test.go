package eval

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"strings"
	"testing"
	"time"
)

// sampleReport builds a report with one task per outcome.
func sampleReport() *SuiteReport {
	task := func(id string, turn TurnReport) TaskReport {
		tr := &Transcript{}
		if turn.Error != "" {
			tr.Err = errors.New(turn.Error)
		}
		turn.Outcome = turnOutcome(turn.Grades, tr, PassPolicy{})
		trial := TrialReport{TaskID: id, Trial: 1, Latency: time.Second, Turns: []TurnReport{turn}}
		trial.settle()
		return aggregateTask(Task{ID: id}, []TrialReport{trial})
	}
	ok := Grade{Grader: "contains", Pass: true, Score: 1}
	tasks := []TaskReport{
		task("ok", TurnReport{Grades: []Grade{ok}}),
		task("bad", TurnReport{Grades: []Grade{{Grader: "contains", Reason: "missing \"Paris\""}}}),
		task("maybe", TurnReport{Grades: []Grade{{Grader: "judge", Unknown: true, Reason: "too vague"}}}),
		task("broken", TurnReport{Grades: []Grade{ok}, Error: "401 invalid key"}),
	}
	return &SuiteReport{
		Suite: "demo", StartedAt: time.Unix(0, 0), Tasks: tasks,
		Summary: summarize(tasks, 0.9, 3*time.Second),
	}
}

func TestWriteJSONRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJSON(&buf, sampleReport()); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var back SuiteReport
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	if back.Suite != "demo" || len(back.Tasks) != 4 {
		t.Fatalf("round-trip mismatch: %+v", back.Summary)
	}
	s := back.Summary
	if s.Passed != 1 || s.Failed != 1 || s.Inconclusive != 1 || s.Errored != 1 {
		t.Fatalf("summary counts = %+v", s)
	}
	if want := 1.0 / 3; s.PassRate != want {
		t.Fatalf("pass rate = %v, want %v (inconclusive left out)", s.PassRate, want)
	}
	if got := back.Tasks[3].Outcome; got != OutcomeError {
		t.Fatalf("outcome = %q, want error", got)
	}
}

func TestWriteJUnit(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJUnit(&buf, sampleReport()); err != nil {
		t.Fatalf("WriteJUnit: %v", err)
	}
	var doc struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
		Skipped  int `xml:"skipped,attr"`
		Errors   int `xml:"errors,attr"`
		Suites   []struct {
			Cases []struct {
				Name    string `xml:"name,attr"`
				Failure *struct {
					Message string `xml:"message,attr"`
					Body    string `xml:",chardata"`
				} `xml:"failure"`
				Error *struct {
					Body string `xml:",chardata"`
				} `xml:"error"`
				Skipped *struct{} `xml:"skipped"`
			} `xml:"testcase"`
		} `xml:"testsuite"`
	}
	if err := xml.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("xml unmarshal: %v\n%s", err, buf.String())
	}
	if doc.Tests != 4 || doc.Failures != 1 || doc.Errors != 1 || doc.Skipped != 1 {
		t.Fatalf("junit counts: tests=%d failures=%d errors=%d skipped=%d", doc.Tests, doc.Failures, doc.Errors, doc.Skipped)
	}
	cases := doc.Suites[0].Cases
	if len(cases) != 4 {
		t.Fatalf("expected 4 testcases, got %d", len(cases))
	}
	if e := cases[3].Error; e == nil || !strings.Contains(e.Body, "401 invalid key") {
		t.Fatalf("a failed run should be an <error> with its cause: %+v", e)
	}
	var badFailure string
	for _, c := range cases {
		if c.Name == "bad" && c.Failure != nil {
			badFailure = c.Failure.Body
		}
	}
	if !strings.Contains(badFailure, "Paris") {
		t.Fatalf("failure body should carry grade reason, got %q", badFailure)
	}
}

func TestWriteJUnitSanitizesControlChars(t *testing.T) {
	rep := &SuiteReport{Suite: "s", Tasks: []TaskReport{{TaskID: "bad", Outcome: OutcomeFailed, Trials: []TrialReport{{
		Trial: 1, Outcome: OutcomeFailed,
		Turns: []TurnReport{{Grades: []Grade{{Grader: "contains", Reason: "got \x00\x01 junk"}}}},
	}}}}}
	var buf bytes.Buffer
	if err := WriteJUnit(&buf, rep); err != nil {
		t.Fatalf("WriteJUnit: %v", err)
	}
	if bytes.ContainsAny(buf.Bytes(), "\x00\x01") {
		t.Fatalf("control chars leaked into JUnit XML")
	}
	var doc struct{}
	if err := xml.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("sanitized XML must still parse: %v", err)
	}
}

func TestWriteMarkdown(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMarkdown(&buf, sampleReport()); err != nil {
		t.Fatalf("WriteMarkdown: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Eval: `demo`", "1/4 passed (33.3%), 1 failed, 1 errored, 1 inconclusive", "| `ok` | PASS |", "| `bad` | FAIL |", "| `maybe` | INCONCLUSIVE |", "| `broken` | ERROR |", "Paris", "too vague", "401 invalid key", "below threshold"} {
		if !strings.Contains(out, want) {
			t.Fatalf("markdown missing %q\n%s", want, out)
		}
	}
}

func TestWriteMarkdownQuotesModelText(t *testing.T) {
	trial := TrialReport{Trial: 1, Outcome: OutcomeFailed, Turns: []TurnReport{{Outcome: OutcomeFailed,
		Grades: []Grade{{Grader: "judge", Reason: "says `@octocat`\n\n</details>\n![x](http://evil.example/p.png)"}}}}}
	rep := &SuiteReport{Suite: "s", Tasks: []TaskReport{{TaskID: "a|b</summary>", Outcome: OutcomeFailed, Trials: []TrialReport{trial}}}}
	var buf bytes.Buffer
	if err := WriteMarkdown(&buf, rep); err != nil {
		t.Fatalf("WriteMarkdown: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"| `a\\|b</summary>` | FAIL |",
		"<summary><code>a|b&lt;/summary&gt;</code> — failed</summary>",
		"- `` trial 1 turn 0: judge: says `@octocat` </details> ![x](http://evil.example/p.png) ``\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown missing %q\n%s", want, out)
		}
	}
}

func TestCodeSpan(t *testing.T) {
	for in, want := range map[string]string{
		"":        "",
		"a":       "`a`",
		"a\r\n b": "`a b`",
		"`a`":     "`` `a` ``",
		"x```y":   "```` x```y ````",
	} {
		if got := codeSpan(in); got != want {
			t.Errorf("codeSpan(%q) = %q, want %q", in, got, want)
		}
	}
}
