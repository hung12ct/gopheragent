// Package agentmetrics exposes a Prometheus / OpenMetrics HTTP handler for a
// gopheragent BudgetTracker. It lives outside pkg/agent so applications that
// embed the agent loop in a CLI or batch tool do not transitively import
// net/http.
//
// Usage:
//
//	bt := agent.NewBudgetTracker(100_000)
//	loop.OnEvent(bt.Handler())
//	http.Handle("/metrics", agentmetrics.Handler(bt))
//
// The output is OpenMetrics 1.0, which Prometheus and compatible scrapers
// ingest directly.
package agentmetrics

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

// Handler returns an http.Handler that renders the tracker's per-session token
// and dollar usage in OpenMetrics text format.
//
// Metrics emitted:
//
//   - gopheragent_session_prompt_tokens_total{session_key}     (counter)
//   - gopheragent_session_completion_tokens_total{session_key} (counter)
//   - gopheragent_session_tokens_total{session_key}            (counter, sum of the two above)
//   - gopheragent_session_cost_usd_total{session_key}          (counter, billed or estimated dollars)
//   - gopheragent_session_budget_tokens{session_key}           (gauge, the configured ceiling)
//   - gopheragent_session_budget_remaining_tokens{session_key} (gauge, budget - total; omitted when Budget == 0)
//   - gopheragent_session_budget_usd{session_key}              (gauge, the configured dollar ceiling)
//   - gopheragent_session_budget_remaining_usd{session_key}    (gauge, budget - cost; omitted when BudgetUSD == 0)
//
// Cardinality note: every distinct session_key produces its own series. If the
// tracker is used with short-lived per-request keys, the caller should reset
// or evict entries when a session ends so the exporter does not carry a
// growing label set.
func Handler(bt *agent.BudgetTracker) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/openmetrics-text; version=1.0.0; charset=utf-8")
		_, _ = w.Write(render(bt))
	})
}

// render produces the scrape body. Kept separate from Handler so tests can
// assert on the exact text without spinning up an HTTP server.
func render(bt *agent.BudgetTracker) []byte {
	snap := bt.Snapshot()
	// Sorted keys keep the output deterministic.
	keys := slices.Sorted(maps.Keys(snap))
	tokens, dollars := bt.Budget, bt.BudgetUSD

	var buf bytes.Buffer
	family := func(name, metricType, help string, value func(agent.TokenUsage) float64) {
		writeFamily(&buf, name, metricType, help, keys, snap, value)
	}
	family("gopheragent_session_prompt_tokens", "counter",
		"Cumulative prompt tokens consumed by the session.",
		func(u agent.TokenUsage) float64 { return float64(u.PromptTokens) })
	family("gopheragent_session_completion_tokens", "counter",
		"Cumulative completion tokens produced for the session.",
		func(u agent.TokenUsage) float64 { return float64(u.CompletionTokens) })
	family("gopheragent_session_tokens", "counter",
		"Cumulative total tokens (prompt + completion) accounted against the session budget.",
		func(u agent.TokenUsage) float64 { return float64(u.TotalTokens) })
	family("gopheragent_session_cost_usd", "counter",
		"Cumulative dollars, billed or estimated, accounted against the session budget.",
		func(u agent.TokenUsage) float64 { return u.CostUSD })
	family("gopheragent_session_budget_tokens", "gauge",
		"Configured token budget for the session (0 means enforcement is disabled).",
		func(agent.TokenUsage) float64 { return float64(tokens) })
	if tokens > 0 {
		family("gopheragent_session_budget_remaining_tokens", "gauge",
			"Tokens remaining before the budget is exhausted (negative when over).",
			func(u agent.TokenUsage) float64 { return float64(tokens - u.TotalTokens) })
	}
	family("gopheragent_session_budget_usd", "gauge",
		"Configured dollar budget for the session (0 means enforcement is disabled).",
		func(agent.TokenUsage) float64 { return dollars })
	if dollars > 0 {
		family("gopheragent_session_budget_remaining_usd", "gauge",
			"Dollars remaining before the budget is exhausted (negative when over).",
			func(u agent.TokenUsage) float64 { return dollars - u.CostUSD })
	}

	buf.WriteString("# EOF\n")
	return buf.Bytes()
}

// writeFamily writes one metric family. OpenMetrics names a counter family
// without the _total suffix that each of its samples must carry, so name is
// given without it.
func writeFamily(
	buf *bytes.Buffer,
	name, metricType, help string,
	keys []string, snap map[string]agent.TokenUsage,
	value func(agent.TokenUsage) float64,
) {
	fmt.Fprintf(buf, "# HELP %s %s\n", name, help)
	fmt.Fprintf(buf, "# TYPE %s %s\n", name, metricType)
	sample := name
	if metricType == "counter" {
		sample += "_total"
	}
	for _, k := range keys {
		fmt.Fprintf(buf, "%s{session_key=\"%s\"} %s\n", sample, escapeLabel(k), strconv.FormatFloat(value(snap[k]), 'f', -1, 64))
	}
}

// escapeLabel escapes label values per the OpenMetrics / Prometheus text spec:
// backslash, double quote, and newline. Carriage returns are turned into \n as
// well since they are equally disallowed unescaped.
var labelEscaper = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	"\n", `\n`,
	"\r", `\n`,
)

func escapeLabel(v string) string { return labelEscaper.Replace(v) }
