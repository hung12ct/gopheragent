package eval

import (
	"fmt"
	"html"
	"io"
	"strings"
	"time"
)

// WriteMarkdown writes a PR-comment-friendly summary: a per-task table plus
// collapsible details of what did not pass. Names and reasons are shown as code:
// reasons quote the model, and an @mention, image or link in them must not work
// in a posted comment.
func WriteMarkdown(w io.Writer, rep *SuiteReport) error {
	var b strings.Builder
	s := rep.Summary
	fmt.Fprintf(&b, "## Eval: %s — %s\n\n", codeSpan(rep.Suite), s)
	b.WriteString("| Task | Result | pass@k | pass^k | Tokens | Cost | Latency (avg) |\n")
	b.WriteString("|------|--------|--------|--------|-------:|-----:|--------------:|\n")
	for _, task := range rep.Tasks {
		toks, cost, lat := taskAverages(task)
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %d | $%.4f | %s |\n",
			strings.ReplaceAll(codeSpan(task.TaskID), "|", `\|`), taskLabel(task), yesNo(task.PassAtK), yesNo(task.PassAllK),
			toks, cost, lat.Round(time.Millisecond))
	}
	writeProblemSections(&b, rep)
	fmt.Fprintf(&b, "\nTotals: %d tokens · $%.4f · %s\n",
		s.TotalUsage.TotalTokens, s.TotalCostUSD, s.Duration.Round(time.Millisecond))
	if s.JudgeUsage.TotalTokens > 0 {
		fmt.Fprintf(&b, "\nJudges, on top: %d tokens", s.JudgeUsage.TotalTokens)
		if s.JudgeUsage.CostUSD > 0 {
			fmt.Fprintf(&b, " · $%.4f", s.JudgeUsage.CostUSD)
		}
		b.WriteByte('\n')
	}
	if s.BelowThreshold {
		b.WriteString("\n⚠️ Pass rate below threshold.\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// writeProblemSections appends a collapsible <details> block per task that
// did not pass.
func writeProblemSections(b *strings.Builder, rep *SuiteReport) {
	for _, task := range rep.Tasks {
		if task.Outcome == OutcomePassed {
			continue
		}
		lines := problems(task)
		if len(lines) == 0 {
			continue
		}
		fmt.Fprintf(b, "\n<details><summary><code>%s</code> — %s</summary>\n\n", html.EscapeString(oneLine(task.TaskID)), task.Outcome)
		for _, line := range lines {
			fmt.Fprintf(b, "- %s\n", codeSpan(line))
		}
		b.WriteString("\n</details>\n")
	}
}

// codeSpan renders s as inline code on one line, whatever backticks it holds.
func codeSpan(s string) string {
	s = oneLine(s)
	if s == "" {
		return ""
	}
	longest, run := 0, 0
	for i := range len(s) {
		if s[i] != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	fence := strings.Repeat("`", longest+1)
	if longest > 0 {
		s = " " + s + " " // a backtick at an end would join the fence
	}
	return fence + s + fence
}

// oneLine joins the words of s with single spaces.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// taskAverages returns mean tokens, cost, and latency across a task's trials.
func taskAverages(task TaskReport) (int, float64, time.Duration) {
	n := len(task.Trials)
	if n == 0 {
		return 0, 0, 0
	}
	var toks int
	var cost float64
	var lat time.Duration
	for _, tr := range task.Trials {
		toks += tr.Usage.TotalTokens
		cost += tr.CostUSD
		lat += tr.Latency
	}
	return toks / n, cost / float64(n), lat / time.Duration(n)
}

// taskLabel renders a task's outcome for the table.
func taskLabel(task TaskReport) string {
	switch task.Outcome {
	case OutcomePassed:
		return "PASS"
	case OutcomeInconclusive:
		return "INCONCLUSIVE"
	case OutcomeError:
		return "ERROR"
	default:
		return "FAIL"
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
