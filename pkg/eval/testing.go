package eval

import (
	"context"
	"strings"
	"testing"
)

// RunT runs a suite as Go subtests — one t.Run per task. A task that
// failed or errored reports why via t.Errorf, so `go test` output points
// straight at what broke; an inconclusive one is skipped. It returns the full report
// so a test can additionally assert on usage, cost, or pass rate.
//
// With a Target backed by llmfake.ScriptedProvider this is fully
// deterministic and needs no API keys — the shape the library's own CI uses.
func RunT(t *testing.T, r *Runner, s Suite) *SuiteReport {
	t.Helper()
	rep, err := r.RunSuite(context.Background(), s)
	if err != nil {
		t.Fatalf("eval: RunSuite: %v", err)
	}
	for _, task := range rep.Tasks {
		t.Run(task.TaskID, func(t *testing.T) {
			lines := problems(task)
			switch task.Outcome {
			case OutcomePassed:
			case OutcomeInconclusive:
				t.Skipf("inconclusive:\n%s", strings.Join(lines, "\n"))
			default:
				t.Errorf("%s, %s:\n%s", task.Outcome, passedTrials(task), strings.Join(lines, "\n"))
			}
		})
	}
	return rep
}
