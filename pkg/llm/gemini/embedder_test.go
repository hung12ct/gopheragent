package gemini

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/genai"
)

func TestEmbedder_DefaultModelAndNoTaskType(t *testing.T) {
	var path, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"embeddings":[{"values":[0.1,0.2]}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GEMINI_API_KEY", "test-key")
	e, err := NewEmbedder("", "")
	if err != nil {
		t.Fatalf("NewEmbedder: %v", err)
	}
	e.client, err = genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey: "test-key", Backend: genai.BackendGeminiAPI, HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if _, err := e.Embed(context.Background(), []string{"hi"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if !strings.Contains(path, defaultEmbeddingModel) {
		t.Fatalf("path = %q, want model %s", path, defaultEmbeddingModel)
	}
	if strings.Contains(strings.ToLower(body), "tasktype") {
		t.Fatalf("request carries a task type: %s", body)
	}
}
