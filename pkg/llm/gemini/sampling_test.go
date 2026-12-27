package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"google.golang.org/genai"
)

func TestApplySampling_StampsAllKnobs(t *testing.T) {
	p, err := New("test-key", "", WithTemperature(0.7), WithTopP(0.9), WithSeed(42))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	config := &genai.GenerateContentConfig{}
	p.applySampling(config)
	if config.Temperature == nil || *config.Temperature != float32(0.7) {
		t.Fatalf("expected temperature 0.7, got %v", config.Temperature)
	}
	if config.TopP == nil || *config.TopP != float32(0.9) {
		t.Fatalf("expected top_p 0.9, got %v", config.TopP)
	}
	if config.Seed == nil || *config.Seed != 42 {
		t.Fatalf("expected seed 42, got %v", config.Seed)
	}
}

func TestApplySampling_ZeroTemperatureIsHonored(t *testing.T) {
	p, err := New("test-key", "", WithTemperature(0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	config := &genai.GenerateContentConfig{}
	p.applySampling(config)
	if config.Temperature == nil || *config.Temperature != 0 {
		t.Fatalf("explicit 0 must be stamped, got %v", config.Temperature)
	}
}

func TestApplySampling_UnsetLeavesProviderDefaults(t *testing.T) {
	p, err := New("test-key", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	config := &genai.GenerateContentConfig{}
	p.applySampling(config)
	if config.Temperature != nil || config.TopP != nil || config.Seed != nil {
		t.Fatalf("unset sampling must not touch config, got %+v", config)
	}
}

func TestWithMaxTokens(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"o\"}]},\"finishReason\":\"MAX_TOKENS\"}]}\r\n\r\n")
	}))
	defer srv.Close()
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey: "k", Backend: genai.BackendGeminiAPI, HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range []Option{WithMaxTokens(7), WithTopP(1)} {
		p := &Provider{client: client, model: "m"}
		opt(p)
		ch := make(chan agent.StreamEvent, 16)
		_, err := p.GenerateStream(context.Background(), []history.Message{{Role: "user", Content: "hi"}}, nil, ch)
		if !errors.Is(err, agent.ErrLLMTruncated) {
			t.Fatalf("err = %v", err)
		}
		close(ch)
		for ev := range ch {
			if l, ok := ev.Payload.(agent.LimitExhaustedEvent); ok && l.Limit != int(p.maxTokens) {
				t.Fatalf("limit event = %+v", l)
			}
		}
	}
	first, _ := bodies[0]["generationConfig"].(map[string]any)
	second, _ := bodies[1]["generationConfig"].(map[string]any)
	if first["maxOutputTokens"] != 7.0 || second["maxOutputTokens"] != nil {
		t.Fatalf("maxOutputTokens = %v set, %v unset", first["maxOutputTokens"], second["maxOutputTokens"])
	}
}
