package eval

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

// Grade is one grader's verdict on one Transcript.
type Grade struct {
	Grader string  `json:"grader"`
	Pass   bool    `json:"pass"`
	Score  float64 `json:"score"`            // 0..1; code graders emit 0 or 1
	Reason string  `json:"reason,omitempty"` // human-readable why (esp. on failure)
	// Unknown marks a verdict the grader could not determine (a judge escape
	// hatch). Unknown grades leave the decision to the turn's other graders;
	// when there is no other, the turn is inconclusive.
	Unknown bool `json:"unknown,omitempty"`
	// AcceptsError says the grader looked at the run's own failure
	// (Transcript.Err) and passed because of it, as FailsWith does. Without
	// it, passing grades leave a failed run an error.
	AcceptsError bool `json:"accepts_error,omitempty"`
	// Err is a grader infrastructure failure (LLM call failed, panic), not a
	// finding about the agent. It makes the turn an error unless another
	// grader found it wrong.
	Err error `json:"-"`
	// ErrMessage is Err.Error(), for serialization. The runner fills it in.
	ErrMessage string `json:"error,omitempty"`
	// Usage is what the grader's own model calls spent; CostUSD is set only
	// when the provider bills per call.
	Usage agent.TokenUsage `json:"usage,omitzero"`
}

// Grader scores one Transcript. Implementations must be safe for concurrent
// use: the runner may grade trials in parallel.
type Grader interface {
	Name() string
	Grade(ctx context.Context, tr *Transcript) Grade
}

// graderFunc adapts a closure to Grader.
type graderFunc struct {
	name string
	fn   func(ctx context.Context, tr *Transcript) Grade
}

func (g graderFunc) Name() string { return g.name }
func (g graderFunc) Grade(ctx context.Context, tr *Transcript) Grade {
	grade := g.fn(ctx, tr)
	if grade.Grader == "" {
		grade.Grader = g.name
	}
	return grade
}

// GraderFunc adapts a closure into a Grader. name labels the grade in reports.
func GraderFunc(name string, fn func(ctx context.Context, tr *Transcript) Grade) Grader {
	return graderFunc{name: name, fn: fn}
}

// pass builds a passing Grade; fail builds a failing one, both scored 1/0.
func pass(name string) Grade { return Grade{Grader: name, Pass: true, Score: 1} }
func fail(name, reason string) Grade {
	return Grade{Grader: name, Pass: false, Score: 0, Reason: reason}
}

// checksNothing is the grade of a grader that was given nothing to look for
// and would pass any transcript.
func checksNothing(name string) Grade {
	return Grade{Grader: name, Err: fmt.Errorf("eval: grader %s was given nothing to check", name)}
}

// blank reports whether substrs would be found in every answer.
func blank(substrs []string) bool {
	return !slices.ContainsFunc(substrs, func(s string) bool { return s != "" })
}

// Contains passes when FinalAnswer contains every substring (case-sensitive).
func Contains(substrs ...string) Grader {
	const name = "contains"
	return GraderFunc(name, func(_ context.Context, tr *Transcript) Grade {
		if blank(substrs) {
			return checksNothing(name)
		}
		for _, s := range substrs {
			if !strings.Contains(tr.FinalAnswer, s) {
				return fail(name, fmt.Sprintf("answer missing %q", s))
			}
		}
		return pass(name)
	})
}

// ContainsFold is Contains with case-insensitive matching.
func ContainsFold(substrs ...string) Grader {
	const name = "contains_fold"
	return GraderFunc(name, func(_ context.Context, tr *Transcript) Grade {
		if blank(substrs) {
			return checksNothing(name)
		}
		lower := strings.ToLower(tr.FinalAnswer)
		for _, s := range substrs {
			if !strings.Contains(lower, strings.ToLower(s)) {
				return fail(name, fmt.Sprintf("answer missing %q (fold)", s))
			}
		}
		return pass(name)
	})
}

// Regexp passes when FinalAnswer matches pattern. It compiles once at
// construction and panics on a bad pattern (like regexp.MustCompile), so
// misconfiguration fails loudly at wiring time, not mid-suite.
func Regexp(pattern string) Grader {
	const name = "regexp"
	re := regexp.MustCompile(pattern)
	return GraderFunc(name, func(_ context.Context, tr *Transcript) Grade {
		if re.MatchString(tr.FinalAnswer) {
			return pass(name)
		}
		return fail(name, fmt.Sprintf("answer does not match /%s/", pattern))
	})
}

// Exact passes when FinalAnswer equals want after trimming surrounding space.
func Exact(want string) Grader {
	const name = "exact"
	want = strings.TrimSpace(want)
	return GraderFunc(name, func(_ context.Context, tr *Transcript) Grade {
		if strings.TrimSpace(tr.FinalAnswer) == want {
			return pass(name)
		}
		return fail(name, fmt.Sprintf("answer != %q", want))
	})
}

// NoError passes when the run finished cleanly (no error, terminated "done").
func NoError() Grader {
	const name = "no_error"
	return GraderFunc(name, func(_ context.Context, tr *Transcript) Grade {
		if tr.Err == nil && tr.TerminatedBy == "done" {
			return pass(name)
		}
		reason := "terminated " + tr.TerminatedBy
		if tr.Err != nil {
			reason = tr.Err.Error()
		}
		return fail(name, reason)
	})
}

// FailsWith passes when the run ended in an error whose text contains substr
// ("" accepts any error). It is how a task expects a failure, such as a guard
// that must stop the run: without it a failed run is an error whatever its
// other graders say.
func FailsWith(substr string) Grader {
	const name = "fails_with"
	return GraderFunc(name, func(_ context.Context, tr *Transcript) Grade {
		switch {
		case tr.Err == nil:
			return fail(name, "the run did not fail")
		case !strings.Contains(tr.Err.Error(), substr):
			return fail(name, fmt.Sprintf("error %q does not contain %q", tr.Err.Error(), substr))
		}
		g := pass(name)
		g.AcceptsError = true
		return g
	})
}

// All passes only when every sub-grader that decided passes; Score is their
// minimum. A sub-grader's error is All's error unless another one fails.
func All(gs ...Grader) Grader {
	const name = "all"
	return GraderFunc(name, func(ctx context.Context, tr *Transcript) Grade {
		out := Grade{Grader: name, Unknown: true, Score: 1}
		for _, g := range gs {
			sub := g.Grade(ctx, tr)
			addUsage(&out.Usage, sub.Usage)
			switch {
			case sub.Err != nil:
				if out.Err == nil {
					out.Err = fmt.Errorf("%s: %w", g.Name(), sub.Err)
				}
			case sub.Unknown:
			case !sub.Pass:
				return Grade{Grader: name, Score: min(out.Score, sub.Score), Usage: out.Usage, Reason: g.Name() + ": " + sub.Reason}
			default:
				out.Pass, out.Unknown = true, false
				out.Score = min(out.Score, sub.Score)
				out.AcceptsError = out.AcceptsError || sub.AcceptsError
			}
		}
		return undecided(out, "no sub-grader decided")
	})
}

// Any passes when at least one sub-grader passes; Score is the maximum. When
// none passes, a failure decides before an error, and an error before unknown.
func Any(gs ...Grader) Grader {
	const name = "any"
	return GraderFunc(name, func(ctx context.Context, tr *Transcript) Grade {
		out := Grade{Grader: name, Unknown: true}
		var reasons []string
		for _, g := range gs {
			sub := g.Grade(ctx, tr)
			addUsage(&out.Usage, sub.Usage)
			switch {
			case sub.Err != nil:
				if out.Err == nil {
					out.Err = fmt.Errorf("%s: %w", g.Name(), sub.Err)
				}
			case sub.Unknown:
			case sub.Pass:
				return Grade{Grader: name, Pass: true, Score: max(out.Score, sub.Score), AcceptsError: sub.AcceptsError, Usage: out.Usage}
			default:
				out.Unknown = false
				out.Score = max(out.Score, sub.Score)
				reasons = append(reasons, g.Name()+": "+sub.Reason)
			}
		}
		if len(reasons) > 0 {
			out.Err = nil
			out.Reason = "none passed [" + strings.Join(reasons, "; ") + "]"
			return out
		}
		return undecided(out, "no sub-grader decided")
	})
}

// undecided clears the verdict of a combined grade that has an error or that
// no sub-grader decided.
func undecided(g Grade, reason string) Grade {
	if g.Err != nil {
		return Grade{Grader: g.Grader, Err: g.Err, Usage: g.Usage}
	}
	if g.Unknown {
		return Grade{Grader: g.Grader, Unknown: true, Reason: reason, Usage: g.Usage}
	}
	return g
}
