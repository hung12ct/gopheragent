package eval

import (
	"fmt"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

// Outcome is what an eval found out about a turn, a trial or a task. Only
// OutcomePassed is a pass: a check that could not run, or that ran and could
// not decide, is never reported as one.
type Outcome string

const (
	// OutcomePassed: something was checked, and every check that decided held.
	OutcomePassed Outcome = "passed"
	// OutcomeInconclusive: nothing decided. Every grader answered unknown, or
	// there was no grader.
	OutcomeInconclusive Outcome = "inconclusive"
	// OutcomeError: the eval itself broke. A grader or the target factory
	// failed, or the run failed and no grader spoke for that failure.
	OutcomeError Outcome = "error"
	// OutcomeFailed: a grader found the agent's result wrong.
	OutcomeFailed Outcome = "failed"
)

// rank orders outcomes from best to worst; "" (an ungraded turn, which has no
// say) comes first.
func (o Outcome) rank() int {
	switch o {
	case "":
		return 0
	case OutcomePassed:
		return 1
	case OutcomeInconclusive:
		return 2
	case OutcomeError:
		return 3
	default:
		return 4
	}
}

// worst returns the outcome that decides for both: failed, then error, then
// inconclusive, then passed. A failure stands whatever else went wrong, and a
// part that was not decided is not made up for by one that passed.
func worst(a, b Outcome) Outcome {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// gradesOutcome applies a PassPolicy to one turn's grades. Unknown grades
// leave the decision to the others. It returns "" when there are no grades.
func gradesOutcome(grades []Grade, policy PassPolicy) Outcome {
	if len(grades) == 0 {
		return ""
	}
	out := OutcomeInconclusive
	var sum float64
	var scored int
	var errored, failed bool
	for _, g := range grades {
		switch {
		case g.Err != nil:
			errored = true
		case g.Unknown:
		default:
			sum += g.Score
			scored++
			failed = failed || !g.Pass
		}
	}
	if scored > 0 {
		out = OutcomePassed
		if policy.MinScore > 0 {
			failed = sum/float64(scored) < policy.MinScore
		}
	}
	switch {
	case errored && policy.MinScore > 0:
		return OutcomeError // the mean lacks a score, so it decides nothing
	case failed:
		return OutcomeFailed
	case errored:
		return OutcomeError
	}
	return out
}

// turnOutcome combines a turn's grades with how its run ended. A failed run
// passes only when a grader that looked at the failure accepts it
// (Grade.AcceptsError): checks for something absent, such as NoHITL, hold for
// a run that never got anywhere.
func turnOutcome(grades []Grade, tr *Transcript, policy PassPolicy) Outcome {
	out := gradesOutcome(grades, policy)
	if tr.Err == nil {
		return out
	}
	for _, g := range grades {
		if g.Pass && g.AcceptsError {
			return out
		}
	}
	return worst(out, OutcomeError)
}

// addTurn appends a captured turn and its usage to the trial.
func (r *TrialReport) addTurn(tr *Transcript) {
	r.Turns = append(r.Turns, TurnReport{
		TurnIndex: tr.TurnIndex, Input: tr.Input.Content, FinalAnswer: tr.FinalAnswer,
		ToolCalls: tr.ToolCalls, Error: tr.ErrMessage,
	})
	addUsage(&r.Usage, tr.Usage)
	r.CostUSD += tr.CostUSD
	r.Latency += tr.Latency
	r.TerminatedBy = tr.TerminatedBy
}

// settle derives the trial's outcome from its turns and harness error.
func (r *TrialReport) settle() {
	var out Outcome
	for i := range r.Turns {
		out = worst(out, r.Turns[i].Outcome)
	}
	if r.Error != "" {
		out = worst(out, OutcomeError)
	}
	if out == "" {
		out = OutcomeInconclusive
	}
	r.Outcome, r.Pass = out, out == OutcomePassed
}

// aggregateTask folds a task's trials into a TaskReport, computing pass@k /
// pass^k and the policy-selected outcome. Under pass@k one passing trial
// settles it; otherwise the worst trial does.
func aggregateTask(task Task, trials []TrialReport) TaskReport {
	rep := TaskReport{TaskID: task.ID, Trials: trials, PassAllK: len(trials) > 0}
	var out Outcome
	for _, tr := range trials {
		out = worst(out, tr.Outcome)
		if tr.Pass {
			rep.PassAtK = true
		} else {
			rep.PassAllK = false
		}
	}
	if rep.PassAtK && !task.Policy.AllTrials {
		out = OutcomePassed
	}
	rep.Outcome, rep.Pass = out, out == OutcomePassed
	return rep
}

// problems lists, one line each, why a task did not pass. Every report prints
// these, so they agree on the reasons.
func problems(task TaskReport) []string {
	var out []string
	for _, tr := range task.Trials {
		if tr.Outcome == OutcomePassed {
			continue
		}
		if tr.Error != "" {
			out = append(out, fmt.Sprintf("trial %d: %s", tr.Trial, tr.Error))
		}
		graded := false
		for _, turn := range tr.Turns {
			graded = graded || len(turn.Grades) > 0
			if turn.Error != "" && turn.Outcome != OutcomePassed {
				out = append(out, fmt.Sprintf("trial %d turn %d: run failed: %s", tr.Trial, turn.TurnIndex, turn.Error))
			}
			before := len(out)
			for _, g := range turn.Grades {
				at := fmt.Sprintf("trial %d turn %d: %s", tr.Trial, turn.TurnIndex, g.Grader)
				switch {
				case g.ErrMessage != "":
					out = append(out, fmt.Sprintf("%s errored: %s", at, g.ErrMessage))
				case g.Unknown:
					out = append(out, fmt.Sprintf("%s undecided: %s", at, g.Reason))
				case !g.Pass:
					out = append(out, fmt.Sprintf("%s: %s", at, g.Reason))
				}
			}
			if turn.Outcome == OutcomeFailed && len(out) == before {
				out = append(out, fmt.Sprintf("trial %d turn %d: mean score below the task's minimum", tr.Trial, turn.TurnIndex))
			}
		}
		if !graded && tr.Outcome == OutcomeInconclusive {
			out = append(out, fmt.Sprintf("trial %d: nothing was graded", tr.Trial))
		}
	}
	return out
}

func addUsage(sum *agent.TokenUsage, u agent.TokenUsage) {
	sum.PromptTokens += u.PromptTokens
	sum.CompletionTokens += u.CompletionTokens
	sum.TotalTokens += u.TotalTokens
	sum.CacheReadTokens += u.CacheReadTokens
	sum.CacheWriteTokens += u.CacheWriteTokens
	sum.CostUSD += u.CostUSD
}
