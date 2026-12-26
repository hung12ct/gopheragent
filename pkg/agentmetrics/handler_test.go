package agentmetrics

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

func usageEvent(t *testing.T, pt, ct, tt int) agent.StreamEvent {
	t.Helper()
	return agent.Event(agent.UsageEvent{Usage: agent.TokenUsage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: tt}})
}

func TestHandler_EmitsUsageAndBudget(t *testing.T) {
	bt := agent.NewBudgetTracker(1000)
	h := bt.Handler()
	h(context.Background(), "alpha", usageEvent(t, 300, 200, 500))
	h(context.Background(), "beta", usageEvent(t, 100, 50, 150))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/metrics", nil)
	Handler(bt).ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "application/openmetrics-text") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}

	body := rec.Body.String()
	mustContain(t, body,
		`# TYPE gopheragent_session_prompt_tokens counter`,
		`gopheragent_session_prompt_tokens_total{session_key="alpha"} 300`,
		`gopheragent_session_completion_tokens_total{session_key="beta"} 50`,
		`gopheragent_session_tokens_total{session_key="alpha"} 500`,
		`gopheragent_session_budget_tokens{session_key="alpha"} 1000`,
		`gopheragent_session_budget_remaining_tokens{session_key="alpha"} 500`,
		`gopheragent_session_budget_remaining_tokens{session_key="beta"} 850`,
	)
	if !strings.HasSuffix(body, "# EOF\n") {
		t.Fatalf("OpenMetrics output must end with '# EOF\\n', got tail: %q", tail(body, 40))
	}
}

func TestHandler_OmitsRemainingWhenBudgetZero(t *testing.T) {
	bt := agent.NewBudgetTracker(0) // track-only, enforcement disabled
	bt.Handler()(context.Background(), "s", usageEvent(t, 10, 20, 30))

	body := string(render(bt))

	if !strings.Contains(body, `gopheragent_session_budget_tokens{session_key="s"} 0`) {
		t.Fatalf("expected budget gauge with value 0, got:\n%s", body)
	}
	if strings.Contains(body, "gopheragent_session_budget_remaining_tokens") {
		t.Fatalf("remaining gauge must be omitted when Budget==0, got:\n%s", body)
	}
}

func TestHandler_EscapesLabelValues(t *testing.T) {
	bt := agent.NewBudgetTracker(100)
	bt.Handler()(context.Background(), `weird"key\with`+"\nnewline", usageEvent(t, 1, 1, 2))

	body := string(render(bt))
	if !strings.Contains(body, `session_key="weird\"key\\with\nnewline"`) {
		t.Fatalf("label escaping failed, body was:\n%s", body)
	}
}

func TestHandler_EmptyTrackerStillValid(t *testing.T) {
	bt := agent.NewBudgetTracker(0)
	body := string(render(bt))
	mustContain(t, body,
		"# TYPE gopheragent_session_prompt_tokens counter",
		"# TYPE gopheragent_session_tokens counter",
	)
	if !strings.HasSuffix(body, "# EOF\n") {
		t.Fatalf("empty output must still terminate with # EOF")
	}
}

func TestHandler_DeterministicOrdering(t *testing.T) {
	bt := agent.NewBudgetTracker(100)
	h := bt.Handler()
	h(context.Background(), "c", usageEvent(t, 1, 1, 2))
	h(context.Background(), "a", usageEvent(t, 1, 1, 2))
	h(context.Background(), "b", usageEvent(t, 1, 1, 2))

	body := string(render(bt))
	a := strings.Index(body, `gopheragent_session_prompt_tokens_total{session_key="a"}`)
	b := strings.Index(body, `gopheragent_session_prompt_tokens_total{session_key="b"}`)
	c := strings.Index(body, `gopheragent_session_prompt_tokens_total{session_key="c"}`)
	if a >= b || b >= c {
		t.Fatalf("session keys must be sorted; got indices a=%d b=%d c=%d", a, b, c)
	}
}

// A counter's family name must not end in _total; its samples must.
func TestHandler_CounterFamiliesAreValidOpenMetrics(t *testing.T) {
	bt := agent.NewBudgetTracker(100)
	bt.Handler()(context.Background(), "s", usageEvent(t, 1, 1, 2))
	counters := map[string]bool{}
	for line := range strings.Lines(string(render(bt))) {
		f := strings.Fields(line)
		if len(f) == 4 && f[1] == "TYPE" && f[3] == "counter" {
			counters[f[2]] = true
			if strings.HasSuffix(f[2], "_total") {
				t.Errorf("counter family %q ends in _total", f[2])
			}
		}
		if name, _, ok := strings.Cut(line, "{"); ok && counters[strings.TrimSuffix(name, "_total")] && !strings.HasSuffix(name, "_total") {
			t.Errorf("counter sample %q lacks _total", name)
		}
	}
	if len(counters) == 0 {
		t.Fatal("no counter families rendered")
	}
}

func TestHandler_ExposesDollars(t *testing.T) {
	bt := agent.NewBudgetTracker(0)
	bt.Charge("s", agent.TokenUsage{TotalTokens: 10, CostUSD: 0.25})
	if body := string(render(bt)); strings.Contains(body, "budget_remaining_usd") {
		t.Fatalf("remaining dollars without a dollar budget:\n%s", body)
	}
	bt.BudgetUSD = 1
	mustContain(t, string(render(bt)),
		"# TYPE gopheragent_session_cost_usd counter",
		`gopheragent_session_cost_usd_total{session_key="s"} 0.25`,
		`gopheragent_session_budget_usd{session_key="s"} 1`,
		`gopheragent_session_budget_remaining_usd{session_key="s"} 0.75`,
	)
}

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Fatalf("output missing expected line %q\n--- body ---\n%s", w, body)
		}
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
