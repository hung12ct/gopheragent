package eval

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// WriteTranscripts writes transcripts as JSONL (one JSON object per line),
// streaming through a buffered writer so memory stays flat regardless of
// count. Persist a run's transcripts to re-grade later without re-running the
// agent (see GradeRecorded).
func WriteTranscripts(w io.Writer, ts []*Transcript) error {
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	for _, tr := range ts {
		if err := enc.Encode(tr); err != nil {
			return fmt.Errorf("eval: write transcripts: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("eval: write transcripts: %w", err)
	}
	return nil
}

// ReadTranscripts reads JSONL transcripts written by WriteTranscripts. It
// reconstructs Transcript.Err from the serialized ErrMessage so replay graders
// (NoError, Judge) behave exactly as they did live.
func ReadTranscripts(r io.Reader) ([]*Transcript, error) {
	var out []*Transcript
	dec := json.NewDecoder(r)
	for {
		var tr Transcript
		if err := dec.Decode(&tr); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("eval: read transcripts: %w", err)
		}
		if tr.ErrMessage != "" {
			tr.Err = errors.New(tr.ErrMessage)
		}
		out = append(out, &tr)
	}
	return out, nil
}

// GradeRecorded re-runs a suite's graders against already-captured transcripts
// without invoking the agent — cheap iteration on a revised judge rubric or a
// tightened trajectory. Transcripts are matched to tasks by TaskID and to
// turns by TurnIndex; a transcript for a task not in the suite is ignored.
//
// The recording must cover the suite: a trial or turn that is missing or
// recorded twice, or a turn whose input is no longer the suite's, makes the
// trial an error. Trials recorded beyond the suite's count are graded too.
func GradeRecorded(ctx context.Context, s Suite, ts []*Transcript) (*SuiteReport, error) {
	if err := s.validate(); err != nil {
		return nil, fmt.Errorf("eval: GradeRecorded: %w", err)
	}
	start := time.Now()
	byTask := indexTranscripts(ts)
	rep := &SuiteReport{Suite: s.Name, StartedAt: start, Tasks: make([]TaskReport, len(s.Tasks))}
	for ti, task := range s.Tasks {
		rep.Tasks[ti] = regradeTask(ctx, s, task, byTask[task.ID])
	}
	rep.Summary = summarize(rep.Tasks, s.PassRateThreshold, time.Since(start))
	return rep, nil
}

// indexTranscripts groups transcripts by task ID then trial number.
func indexTranscripts(ts []*Transcript) map[string]map[int][]*Transcript {
	out := make(map[string]map[int][]*Transcript)
	for _, tr := range ts {
		byTrial := out[tr.TaskID]
		if byTrial == nil {
			byTrial = make(map[int][]*Transcript)
			out[tr.TaskID] = byTrial
		}
		byTrial[tr.Trial] = append(byTrial[tr.Trial], tr)
	}
	return out
}

// regradeTask rebuilds a TaskReport from stored transcripts, in ascending
// trial order for deterministic output. The suite's trials are always
// reported, recorded or not.
func regradeTask(ctx context.Context, s Suite, task Task, byTrial map[int][]*Transcript) TaskReport {
	nums := slices.Collect(maps.Keys(byTrial))
	for n := 1; n <= effectiveTrials(task, s); n++ {
		if _, ok := byTrial[n]; !ok {
			nums = append(nums, n)
		}
	}
	slices.Sort(nums)
	trials := make([]TrialReport, 0, len(nums))
	for _, n := range nums {
		trials = append(trials, regradeTrial(ctx, task, n, byTrial[n], effectiveTimeout(task, s)))
	}
	return aggregateTask(task, trials)
}

// regradeTrial re-grades one trial's turns from stored transcripts.
func regradeTrial(ctx context.Context, task Task, trialNum int, turns []*Transcript, timeout time.Duration) TrialReport {
	slices.SortStableFunc(turns, func(a, b *Transcript) int { return cmp.Compare(a.TurnIndex, b.TurnIndex) })
	out := TrialReport{TaskID: task.ID, Trial: trialNum, TerminatedBy: "done", Error: checkRecording(task, turns)}
	for i, tr := range turns {
		var graders []Grader
		if tr.TurnIndex >= 0 && tr.TurnIndex < len(task.Turns) {
			graders = task.Turns[tr.TurnIndex].Graders
		}
		out.addTurn(tr)
		out.Turns[i].grade(ctx, tr, graders, task.Policy, timeout)
	}
	out.settle()
	return out
}

// checkRecording says how a trial's transcripts, sorted by turn, differ from
// the task's turns; "" when they cover it exactly.
func checkRecording(task Task, turns []*Transcript) string {
	if len(turns) == 0 {
		return "no transcript recorded"
	}
	var issues []string
	next := 0
	for _, tr := range turns {
		for ; next < min(tr.TurnIndex, len(task.Turns)); next++ {
			issues = append(issues, fmt.Sprintf("turn %d was not recorded", next))
		}
		switch {
		case tr.TurnIndex < 0 || tr.TurnIndex >= len(task.Turns):
			issues = append(issues, fmt.Sprintf("recorded turn %d is not in the suite", tr.TurnIndex))
		case tr.TurnIndex < next:
			issues = append(issues, fmt.Sprintf("turn %d was recorded twice", tr.TurnIndex))
		default:
			next++
			if !sameInput(Turn{Input: tr.Input}, task.Turns[tr.TurnIndex]) {
				issues = append(issues, fmt.Sprintf("turn %d was recorded with another input", tr.TurnIndex))
			}
		}
	}
	for ; next < len(task.Turns); next++ {
		issues = append(issues, fmt.Sprintf("turn %d was not recorded", next))
	}
	return strings.Join(issues, "; ")
}

// sameInput compares two inputs in the form a transcript stores them.
func sameInput(a, b Turn) bool {
	aj, errA := json.Marshal(a.message())
	bj, errB := json.Marshal(b.message())
	return errA == nil && errB == nil && bytes.Equal(aj, bj)
}

// TaskFromHistory builds a golden Task from a recorded session: each user
// message opens a turn, the assistant tool calls become an in-order trajectory
// expectation, and the final assistant text becomes a Contains grader. The
// result is a starting scaffold — tighten or relax the generated graders by
// hand. This is the cheapest way to seed a suite from a real conversation.
func TaskFromHistory(id string, msgs []history.Message) Task {
	task := Task{ID: id}
	var cur *Turn
	var calls []ExpectedCall
	var answer string
	flush := func() {
		if cur == nil {
			return
		}
		var graders []Grader
		if len(calls) > 0 {
			graders = append(graders, Trajectory(MatchInOrder, calls))
		}
		if a := strings.TrimSpace(answer); a != "" {
			graders = append(graders, Contains(a))
		}
		cur.Graders = graders
		task.Turns = append(task.Turns, *cur)
		cur, calls, answer = nil, nil, ""
	}
	for _, m := range msgs {
		switch m.Role {
		case "user":
			flush()
			turn := Turn{Input: m}
			cur = &turn
		case "assistant":
			for _, tc := range m.ToolCalls {
				calls = append(calls, ExpectedCall{Name: tc.Name, Args: ArgsExact(tc.Arguments)})
			}
			if m.Content != "" {
				answer = m.Content
			}
		}
	}
	flush()
	return task
}
