package eval

import (
	"fmt"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// Turn is one exchange in a Task's conversation: a user input and the graders
// applied to that turn's Transcript. Multi-turn tasks share one session
// within a trial, so later turns can test memory and anaphora.
type Turn struct {
	Input   history.Message
	Graders []Grader
}

// Task is one test case — a conversation of one or more turns.
type Task struct {
	// ID must be unique within a Suite; it names the JUnit testcase.
	ID string
	// Turns is the conversation; at least one is required.
	Turns []Turn
	// Trials overrides Suite.Trials for this task (0 = inherit).
	Trials int
	// Timeout bounds the agent over one whole trial (all turns). Grading does
	// not count: each turn's graders get the same time again, for themselves.
	// 0 = inherit Suite.Timeout.
	Timeout time.Duration
	// Policy decides pass/fail across graders and trials.
	Policy PassPolicy
}

// PassPolicy decides how grades and trials combine into pass/fail.
type PassPolicy struct {
	// MinScore: a turn passes when the mean score of its grades that are not
	// Unknown is >= MinScore. When 0 (the default), it passes only if each of
	// those grades has Pass=true. A trial passes when its graded turns do.
	MinScore float64
	// AllTrials selects pass^k: the task passes only if every trial passes.
	// Default (false) is pass@k: at least one passing trial passes the task.
	// A task that does not pass takes its worst trial's Outcome.
	AllTrials bool
}

// Suite is a named collection of tasks with shared defaults.
type Suite struct {
	Name  string
	Tasks []Task
	// Trials is the default per-task trial count (min 1 applied at run time).
	Trials int
	// Timeout is the default per-trial timeout (0 = none).
	Timeout time.Duration
	// Concurrency caps parallel trials across the whole suite (min 1).
	Concurrency int
	// PassRateThreshold in [0,1]: RunSuite marks Summary.BelowThreshold when
	// the task pass rate falls under it. 0 disables the check.
	PassRateThreshold float64
}

// validate refuses a suite whose report could not be trusted: reports and
// transcripts name a task by its ID, and a task without turns runs nothing.
func (s Suite) validate() error {
	if len(s.Tasks) == 0 {
		return fmt.Errorf("suite %q has no tasks", s.Name)
	}
	seen := make(map[string]bool, len(s.Tasks))
	for i, t := range s.Tasks {
		switch {
		case t.ID == "":
			return fmt.Errorf("suite %q: task %d has no ID", s.Name, i)
		case seen[t.ID]:
			return fmt.Errorf("suite %q: task ID %q is used twice", s.Name, t.ID)
		case len(t.Turns) == 0:
			return fmt.Errorf("suite %q: task %q has no turns", s.Name, t.ID)
		}
		seen[t.ID] = true
	}
	return nil
}

// message returns the turn's input as it is sent, its role defaulted to user.
func (t Turn) message() history.Message {
	msg := t.Input
	if msg.Role == "" {
		msg.Role = "user"
	}
	return msg
}

// SingleTurn builds a one-turn Task from a plain-text input — the common case.
func SingleTurn(id, input string, graders ...Grader) Task {
	return Task{
		ID:    id,
		Turns: []Turn{{Input: history.Message{Role: "user", Content: input}, Graders: graders}},
	}
}
