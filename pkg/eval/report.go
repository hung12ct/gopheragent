package eval

import (
	"fmt"
	"strings"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

// TurnReport is the graded result of one turn within a trial.
type TurnReport struct {
	TurnIndex   int              `json:"turn_index"`
	Input       string           `json:"input"`
	FinalAnswer string           `json:"final_answer"`
	ToolCalls   []ToolCallRecord `json:"tool_calls,omitempty"`
	Grades      []Grade          `json:"grades"`
	Error       string           `json:"error,omitempty"` // how the agent's run failed, if it did
	// Outcome is empty for a turn without graders whose run went well: it has
	// no say in the trial's outcome.
	Outcome Outcome `json:"outcome,omitempty"`
	Pass    bool    `json:"pass"` // Outcome == OutcomePassed
}

// TrialReport is the result of one attempt at a task (all turns).
type TrialReport struct {
	TaskID       string           `json:"task_id"`
	Trial        int              `json:"trial"`
	Outcome      Outcome          `json:"outcome"`
	Pass         bool             `json:"pass"` // Outcome == OutcomePassed
	Turns        []TurnReport     `json:"turns"`
	Usage        agent.TokenUsage `json:"usage"`
	CostUSD      float64          `json:"cost_usd,omitempty"`
	Latency      time.Duration    `json:"latency"`
	TerminatedBy string           `json:"terminated_by"`
	Error        string           `json:"error,omitempty"` // harness/factory error for this trial
}

// TaskReport aggregates a task's trials. PassAtK (≥1 trial passed) and
// PassAllK (every trial passed) are always computed; Outcome reflects the
// task's PassPolicy.
type TaskReport struct {
	TaskID   string        `json:"task_id"`
	Trials   []TrialReport `json:"trials"`
	Outcome  Outcome       `json:"outcome"`
	Pass     bool          `json:"pass"` // Outcome == OutcomePassed
	PassAtK  bool          `json:"pass_at_k"`
	PassAllK bool          `json:"pass_all_k"`
}

// Summary rolls up a suite run. Tasks is the sum of the four outcome counts.
type Summary struct {
	Tasks        int `json:"tasks"`
	Passed       int `json:"passed"`
	Failed       int `json:"failed"`
	Errored      int `json:"errored"`
	Inconclusive int `json:"inconclusive"`
	// PassRate is Passed over the tasks that were decided: errors count
	// against it, inconclusive tasks are left out. It is 0 when none was.
	PassRate       float64          `json:"pass_rate"`
	TotalUsage     agent.TokenUsage `json:"total_usage"`          // the agent's
	JudgeUsage     agent.TokenUsage `json:"judge_usage,omitzero"` // the graders' (Grade.Usage), not in the totals
	TotalCostUSD   float64          `json:"total_cost_usd,omitempty"`
	Duration       time.Duration    `json:"duration"`
	BelowThreshold bool             `json:"below_threshold"`
}

// String renders the counts on one line, e.g.
// "7/9 passed (87.5%), 1 failed, 1 inconclusive".
func (s Summary) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d/%d passed (%.1f%%)", s.Passed, s.Tasks, s.PassRate*100)
	for _, c := range []struct {
		n    int
		what string
	}{{s.Failed, "failed"}, {s.Errored, "errored"}, {s.Inconclusive, "inconclusive"}} {
		if c.n > 0 {
			fmt.Fprintf(&b, ", %d %s", c.n, c.what)
		}
	}
	return b.String()
}

// SuiteReport is the full result of RunSuite.
type SuiteReport struct {
	Suite     string       `json:"suite"`
	StartedAt time.Time    `json:"started_at"`
	Tasks     []TaskReport `json:"tasks"`
	Summary   Summary      `json:"summary"`
}
