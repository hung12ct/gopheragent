package gemini

import (
	"context"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"google.golang.org/genai"
)

func TestApplyThinking(t *testing.T) {
	cases := []struct {
		model  string
		budget int
		level  genai.ThinkingLevel
		tokens int32 // 0 = no token budget sent
	}{
		{"gemini-3.8-flash", 1024, genai.ThinkingLevelLow, 0},
		{"gemini-3.8-flash", 4096, genai.ThinkingLevelMedium, 0},
		{"gemini-3.8-flash", 16000, genai.ThinkingLevelHigh, 0},
		{"gemini-2.5-flash", 4096, "", 4096},
		{"gemini-2.5-pro", 100000, "", maxThinkingBudget},
	}
	for _, tc := range cases {
		p := &Provider{model: tc.model}
		cfg := &genai.GenerateContentConfig{}
		p.applyThinking(agent.WithThinkingBudget(context.Background(), tc.budget), cfg)
		got := cfg.ThinkingConfig
		if got == nil || !got.IncludeThoughts || got.ThinkingLevel != tc.level {
			t.Fatalf("%s/%d: config = %+v, want level %q with thoughts", tc.model, tc.budget, got, tc.level)
		}
		if (tc.tokens == 0) != (got.ThinkingBudget == nil) || (got.ThinkingBudget != nil && *got.ThinkingBudget != tc.tokens) {
			t.Fatalf("%s/%d: budget = %v, want %d", tc.model, tc.budget, got.ThinkingBudget, tc.tokens)
		}
	}

	cfg := &genai.GenerateContentConfig{}
	(&Provider{model: "gemini-3.8-flash"}).applyThinking(context.Background(), cfg)
	if cfg.ThinkingConfig != nil {
		t.Fatalf("no budget sent a thinking config: %+v", cfg.ThinkingConfig)
	}
}

func TestGenerateStream_ThoughtPartsStayOutOfTheAnswer(t *testing.T) {
	p := streamProvider(t,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"weighing options","thought":true},{"text":"Paris"}]},"finishReason":"STOP"}]}`,
	)
	res, events, err := runStream(t, p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Content != "Paris" {
		t.Fatalf("content = %q, want only the answer", res.Content)
	}
	found := false
	for _, ev := range events {
		if th, ok := ev.Payload.(agent.ThoughtEvent); ok && th.Message == "weighing options" {
			found = true
		}
	}
	if !found {
		t.Fatal("thought summary was not streamed as a ThoughtEvent")
	}
}
