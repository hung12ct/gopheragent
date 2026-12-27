# Evaluation

`pkg/eval` evaluates an agent against a suite of tasks. It checks:

- the tool-call **trajectory** — which tools ran, in what order, with what
  arguments (five match modes: strict, in-order, unordered, subset, superset);
- the final **answer** — `Contains` / `Regexp` / `Exact`, or an LLM-as-judge
  with an `unknown` escape hatch and N-sample majority vote;
- whether a **human-in-the-loop approval gate** fired for a dangerous tool (or,
  with `NoHITL`, that a safe request did *not* trip one);
- and reports **cost, tokens, and latency**, with the judges' own calls apart.

Tasks can be multi-turn conversations sharing one session, run over N trials
with pass@k / pass^k reported, and executed with bounded concurrency.

## Outcomes

| Outcome | Meaning | Pass rate | JUnit | `RunT` |
|---|---|---|---|---|
| `passed` | something was checked, and every check that decided held | counts for | testcase | passes |
| `failed` | a grader found the result wrong | counts against | `<failure>` | fails |
| `error` | a grader broke (a judge without a valid key), or the run failed and no grader expected it | counts against | `<error>` | fails |
| `inconclusive` | no grader decided: the judge answered `unknown`, or nothing is graded | left out | `<skipped>` | skips |

The worst turn decides a trial, in the order failed, error, inconclusive,
passed. Under pass@k one passing trial passes the task; under pass^k the worst
trial decides it.

A failed run is an error even when its graders pass, since "no tool was called"
also holds for a run that never started. When a task expects the failure, say so
with `eval.FailsWith("budget")`, or `fails_with: budget` in YAML.

A suite file is checked when it loads: an unknown field, a task without
expectations, or a check that any answer would meet (`contains: [""]`,
`mode: subset` without calls) is refused. In Go such a grader reports an error.

## Run it two ways

```go
// Inside go test — deterministic with a scripted provider, no API keys.
eval.RunT(t, &eval.Runner{NewTarget: factory}, suite)
```

```bash
# In CI — YAML suite against a real agent; exits non-zero below threshold.
go run ./cmd/gopherevals -suite suite.yaml -agent agent.yaml -junit eval.xml -threshold 0.9
```

Reports emit as JSON, JUnit XML (rendered natively by GitHub Actions), and
Markdown. Capture transcripts once with `-save-transcripts` and re-grade them
against a revised rubric via `-from-transcripts` without re-running the agent.
The recording must match the suite: a missing trial or turn, or an input that
has changed since, is reported as an error.
See [`examples/agent_eval`](../examples/agent_eval).
