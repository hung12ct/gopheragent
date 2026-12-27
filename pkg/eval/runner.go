package eval

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"time"
)

// Runner executes a Suite against targets built by NewTarget.
type Runner struct {
	// NewTarget builds a fresh Target per (task, trial). Required.
	NewTarget TargetFactory
	// Concurrency overrides Suite.Concurrency when > 0.
	Concurrency int
	// Capture tunes transcript capture (KeepEvents, IncludeSubagents).
	Capture CaptureOptions
	// OnTrial, when non-nil, observes each finished trial (progress logging).
	// It is called from worker goroutines and must be concurrency-safe.
	OnTrial func(TrialReport)
	// OnTranscript, when non-nil, receives each turn's raw Transcript as it is
	// captured, before grading. Called from worker goroutines and must be
	// concurrency-safe. Use it to persist transcripts for later re-grading
	// (see WriteTranscripts / GradeRecorded).
	OnTranscript func(*Transcript)
}

// RunSuite executes every (task, trial) pair with bounded concurrency and
// returns the aggregated report. The returned error covers harness failures
// only (nil factory, a suite without tasks, a task without turns or a unique ID); task and grader failures live in the
// report. Grader panics are recovered into Grade.Err, which makes the task
// an error. A cancelled ctx makes the trials it cut short errors but still
// emits a full report.
func (r *Runner) RunSuite(ctx context.Context, s Suite) (*SuiteReport, error) {
	if r.NewTarget == nil {
		return nil, fmt.Errorf("eval: RunSuite: NewTarget factory is nil")
	}
	if err := s.validate(); err != nil {
		return nil, fmt.Errorf("eval: RunSuite: %w", err)
	}
	start := time.Now()
	results := make([][]TrialReport, len(s.Tasks))
	for ti := range s.Tasks {
		results[ti] = make([]TrialReport, effectiveTrials(s.Tasks[ti], s))
	}
	r.dispatch(ctx, s, results)
	rep := &SuiteReport{Suite: s.Name, StartedAt: start, Tasks: make([]TaskReport, len(s.Tasks))}
	for ti := range s.Tasks {
		rep.Tasks[ti] = aggregateTask(s.Tasks[ti], results[ti])
	}
	rep.Summary = summarize(rep.Tasks, s.PassRateThreshold, time.Since(start))
	return rep, nil
}

// dispatch runs all trials with a bounded worker pool, writing each result to
// its pre-allocated slot (distinct indices → no shared-state mutation).
func (r *Runner) dispatch(ctx context.Context, s Suite, results [][]TrialReport) {
	conc := r.Concurrency
	if conc <= 0 {
		conc = s.Concurrency
	}
	if conc < 1 {
		conc = 1
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for ti := range s.Tasks {
		for tri := range results[ti] {
			wg.Add(1)
			sem <- struct{}{}
			go func(ti, tri int) {
				defer wg.Done()
				defer func() { <-sem }()
				tr := r.runTrial(ctx, s, s.Tasks[ti], tri+1)
				results[ti][tri] = tr
				if r.OnTrial != nil {
					r.OnTrial(tr)
				}
			}(ti, tri)
		}
	}
	wg.Wait()
}

// runTrial executes one trial: build a fresh target, run every turn on a
// shared session, then grade the turns and combine them into a TrialReport.
// Grading waits for the last turn, so a slow judge takes no time from the agent.
func (r *Runner) runTrial(ctx context.Context, s Suite, task Task, trial int) TrialReport {
	out := TrialReport{TaskID: task.ID, Trial: trial, TerminatedBy: "done"}
	timeout := effectiveTimeout(task, s)
	transcripts, err := r.runTurns(ctx, task, trial, timeout)
	if err != nil {
		out.Error = err.Error()
	}
	for i, tr := range transcripts {
		out.addTurn(tr)
		out.Turns[i].grade(ctx, tr, task.Turns[i].Graders, task.Policy, timeout)
	}
	out.settle()
	return out
}

// runTurns runs a trial's turns within timeout. The transcripts it returns
// with an error are those of the turns that did run.
func (r *Runner) runTurns(ctx context.Context, task Task, trial int, timeout time.Duration) ([]*Transcript, error) {
	ctx, cancel := withTimeout(ctx, timeout)
	defer cancel()
	target, err := r.NewTarget(ctx, task.ID, trial)
	if err != nil {
		return nil, fmt.Errorf("factory: %w", err)
	}
	// Random, so that no trial goes on with an earlier run's conversation in a
	// store that outlives the run, and free of characters a store may refuse.
	sessionKey := "eval-" + rand.Text()
	out := make([]*Transcript, 0, len(task.Turns))
	for i, turn := range task.Turns {
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("stopped before turn %d of %d: %w", i, len(task.Turns), err)
		}
		tr := Capture(ctx, target, sessionKey, turn.message(), r.Capture)
		tr.TaskID, tr.Trial, tr.TurnIndex = task.ID, trial, i
		if r.OnTranscript != nil {
			r.OnTranscript(tr)
		}
		out = append(out, tr)
	}
	return out, nil
}

// grade runs a turn's graders (panic-safe), which together get timeout, and
// applies the pass policy.
func (r *TurnReport) grade(ctx context.Context, tr *Transcript, graders []Grader, policy PassPolicy, timeout time.Duration) {
	ctx, cancel := withTimeout(ctx, timeout)
	defer cancel()
	for _, g := range graders {
		r.Grades = append(r.Grades, safeGrade(ctx, g, tr))
	}
	r.Outcome = turnOutcome(r.Grades, tr, policy)
	r.Pass = r.Outcome == OutcomePassed
}

// withTimeout is context.WithTimeout, where a timeout of 0 means none.
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// safeGrade calls a grader, converting a panic into a Grade carrying Err, and
// keeps the text of an Err for reports.
func safeGrade(ctx context.Context, g Grader, tr *Transcript) (grade Grade) {
	defer func() {
		if rec := recover(); rec != nil {
			grade = Grade{Grader: g.Name(), Err: fmt.Errorf("eval: grader %s panicked: %v", g.Name(), rec)}
		}
		if grade.Err != nil {
			grade.Pass, grade.ErrMessage = false, grade.Err.Error()
		}
	}()
	return g.Grade(ctx, tr)
}

// summarize rolls up task reports into a Summary.
func summarize(tasks []TaskReport, threshold float64, dur time.Duration) Summary {
	sum := Summary{Tasks: len(tasks), Duration: dur}
	for _, t := range tasks {
		switch t.Outcome {
		case OutcomePassed:
			sum.Passed++
		case OutcomeInconclusive:
			sum.Inconclusive++
		case OutcomeError:
			sum.Errored++
		default:
			sum.Failed++
		}
		for _, tr := range t.Trials {
			addUsage(&sum.TotalUsage, tr.Usage)
			sum.TotalCostUSD += tr.CostUSD
			for _, turn := range tr.Turns {
				for _, g := range turn.Grades {
					addUsage(&sum.JudgeUsage, g.Usage)
				}
			}
		}
	}
	if decided := sum.Tasks - sum.Inconclusive; decided > 0 {
		sum.PassRate = float64(sum.Passed) / float64(decided)
	}
	if threshold > 0 && sum.PassRate < threshold {
		sum.BelowThreshold = true
	}
	return sum
}

// effectiveTrials resolves a task's trial count under a suite (min 1).
func effectiveTrials(t Task, s Suite) int {
	n := t.Trials
	if n == 0 {
		n = s.Trials
	}
	if n < 1 {
		return 1
	}
	return n
}

// effectiveTimeout resolves a task's per-trial timeout under a suite.
func effectiveTimeout(t Task, s Suite) time.Duration {
	if t.Timeout != 0 {
		return t.Timeout
	}
	return s.Timeout
}
