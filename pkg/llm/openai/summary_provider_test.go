package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

func TestNewSummaryProvider_NoKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	_, err := NewSummaryProvider("", "")
	if err == nil {
		t.Fatal("expected error when no API key")
	}
	if !errors.Is(err, err) || err.Error() == "" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewSummaryProvider_WithKey(t *testing.T) {
	sp, err := NewSummaryProvider("sk-test-key", "gpt-4o-mini")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sp == nil {
		t.Fatal("expected non-nil provider")
	}
}

func TestSummaryProvider_EmptyHistory(t *testing.T) {
	sp, _ := NewSummaryProvider("sk-test-key", "gpt-4o-mini")

	// Empty history should return empty string without calling API
	result, err := sp.SummarizeBehaviors(context.Background(), []history.Message{}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "" {
		t.Errorf("expected empty result for empty history, got %q", result)
	}
}

func TestSummaryProvider_SystemOnlyHistory(t *testing.T) {
	sp, _ := NewSummaryProvider("sk-test-key", "gpt-4o-mini")

	msgs := []history.Message{
		{Role: "system", Content: "You are an assistant."},
	}
	// system-only: no real content to summarize — should return empty without calling API
	result, err := sp.SummarizeBehaviors(context.Background(), msgs, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "" {
		t.Errorf("expected empty for system-only history, got %q", result)
	}
}

// summaryServer answers every chat completion with a stream holding content,
// and keeps the last request body.
func summaryServer(t *testing.T, content string) (*SummaryProvider, *[]byte) {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", content)
	}))
	t.Cleanup(srv.Close)
	sp, err := NewSummaryProvider("k", "m", WithBaseURL(srv.URL+"/v1"))
	if err != nil {
		t.Fatalf("NewSummaryProvider: %v", err)
	}
	return sp, &body
}

func TestSummaryProvider_EmptyReplyKeepsProfile(t *testing.T) {
	sp, _ := summaryServer(t, " ")
	got, err := sp.SummarizeBehaviors(context.Background(), []history.Message{{Role: "user", Content: "hi"}}, "likes Go")
	if err != nil || got != "likes Go" {
		t.Fatalf("got %q, %v; want the previous profile", got, err)
	}
}

func TestSummaryProvider_CutsTranscriptByRune(t *testing.T) {
	sp, body := summaryServer(t, "ok")
	msgs := []history.Message{{Role: "user", Content: "a" + strings.Repeat("ế", 400)}}
	if _, err := sp.SummarizeBehaviors(context.Background(), msgs, ""); err != nil {
		t.Fatalf("SummarizeBehaviors: %v", err)
	}
	if bytes.Contains(*body, []byte("\uFFFD")) || bytes.Contains(*body, []byte(`\ufffd`)) {
		t.Fatal("transcript was cut inside a character")
	}
	if !bytes.Contains(*body, []byte("a"+strings.Repeat("ế", 299)+"...")) {
		t.Fatal("transcript does not hold the first 300 characters")
	}
}

// A profile is replaced by the reply, so only a whole one may do it.
func TestSummaryProvider_RefusesAPartialProfile(t *testing.T) {
	const part = `data: {"choices":[{"index":0,"delta":{"content":"likes"}}]}` + "\n\n"
	end := func(reason string) string {
		return `data: {"choices":[{"index":0,"delta":{},"finish_reason":"` + reason + `"}]}` + "\n\n"
	}
	for name, tt := range map[string]struct {
		body string
		ok   bool
	}{
		"refusal":          {part + `data: {"choices":[{"index":0,"delta":{"refusal":"no"}}]}` + "\n\n" + end("stop") + "data: [DONE]\n\n", false},
		"cut after a null": {part + end("null"), false},
		"cut":              {part, false},
		"token cap":        {part + end("length") + "data: [DONE]\n\n", false},
		"filter":           {part + end("content_filter") + "data: [DONE]\n\n", false},
		"complete":         {part + end("stop") + "data: [DONE]\n\n", true},
		"no [DONE]":        {part + end("stop"), true},
		"no finish reason": {part + "data: [DONE]\n\n", true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tt.body) }))
		sp, err := NewSummaryProvider("k", "m", WithBaseURL(srv.URL+"/v1"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := sp.SummarizeBehaviors(context.Background(), []history.Message{{Role: "user", Content: "hi"}}, "old")
		srv.Close()
		if (err == nil) != tt.ok || tt.ok != strings.Contains(got, "likes") {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}
