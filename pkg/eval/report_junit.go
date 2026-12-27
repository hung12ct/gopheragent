package eval

import (
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

// junitTestsuites is the root of a JUnit XML document. GitHub Actions,
// GitLab, and Jenkins render it natively in their test panes.
type junitTestsuites struct {
	XMLName  xml.Name         `xml:"testsuites"`
	Name     string           `xml:"name,attr"`
	Tests    int              `xml:"tests,attr"`
	Failures int              `xml:"failures,attr"`
	Errors   int              `xml:"errors,attr"`
	Skipped  int              `xml:"skipped,attr"`
	Time     float64          `xml:"time,attr"`
	Suites   []junitTestsuite `xml:"testsuite"`
}

type junitTestsuite struct {
	Name     string          `xml:"name,attr"`
	Tests    int             `xml:"tests,attr"`
	Failures int             `xml:"failures,attr"`
	Errors   int             `xml:"errors,attr"`
	Skipped  int             `xml:"skipped,attr"`
	Time     float64         `xml:"time,attr"`
	Cases    []junitTestcase `xml:"testcase"`
}

type junitTestcase struct {
	Name    string        `xml:"name,attr"`
	Time    float64       `xml:"time,attr"`
	Failure *junitProblem `xml:"failure,omitempty"`
	Error   *junitProblem `xml:"error,omitempty"`
	Skipped *junitSkipped `xml:"skipped,omitempty"`
}

type junitProblem struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

type junitSkipped struct {
	Message string `xml:"message,attr,omitempty"`
}

// WriteJUnit writes the report as JUnit XML: one testcase per task, with a
// <failure>, <error> or (for an inconclusive task) <skipped> saying why it
// did not pass.
func WriteJUnit(w io.Writer, rep *SuiteReport) error {
	suite := junitTestsuite{Name: rep.Suite, Tests: len(rep.Tasks), Time: rep.Summary.Duration.Seconds()}
	for _, task := range rep.Tasks {
		tc := junitTestcase{Name: task.TaskID, Time: taskSeconds(task)}
		detail := sanitizeXML(strings.Join(problems(task), "\n"))
		switch task.Outcome {
		case OutcomePassed:
		case OutcomeInconclusive:
			tc.Skipped = &junitSkipped{Message: "inconclusive: " + detail}
			suite.Skipped++
		case OutcomeError:
			tc.Error = &junitProblem{Message: passedTrials(task), Body: detail}
			suite.Errors++
		default:
			tc.Failure = &junitProblem{Message: passedTrials(task), Body: detail}
			suite.Failures++
		}
		suite.Cases = append(suite.Cases, tc)
	}
	doc := junitTestsuites{
		Name: rep.Suite, Tests: suite.Tests, Failures: suite.Failures, Errors: suite.Errors,
		Skipped: suite.Skipped, Time: suite.Time, Suites: []junitTestsuite{suite},
	}
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return fmt.Errorf("eval: write junit: %w", err)
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("eval: write junit: %w", err)
	}
	_, err := io.WriteString(w, "\n")
	return err
}

// taskSeconds sums a task's trial latencies in seconds.
func taskSeconds(task TaskReport) float64 {
	var total float64
	for _, tr := range task.Trials {
		total += tr.Latency.Seconds()
	}
	return total
}

// passedTrials is the one-line summary of a task that did not pass.
func passedTrials(task TaskReport) string {
	passed := 0
	for _, tr := range task.Trials {
		if tr.Pass {
			passed++
		}
	}
	return fmt.Sprintf("%d/%d trials passed", passed, len(task.Trials))
}

// sanitizeXML drops bytes that are invalid in XML 1.0 character data (control
// chars below 0x20 other than tab/newline/carriage-return), which tool results
// or grader reasons can carry, so strict CI XML parsers don't reject the file.
func sanitizeXML(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' || r >= 0x20 {
			return r
		}
		return -1
	}, s)
}
