package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// embedServer embeds each input as the number it starts with, answers a
// batch in reverse order, and records the batch sizes. It refuses what the
// API refuses.
func embedServer(t *testing.T) (*Embedder, func() []int) {
	t.Helper()
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		total := 0
		for _, s := range req.Input {
			total += len(s)
		}
		if len(req.Input) > 2048 || (total > 300_000 && len(req.Input) > 1) {
			http.Error(w, `{"error":{"message":"too large"}}`, http.StatusBadRequest)
			return
		}
		mu.Lock()
		sizes = append(sizes, len(req.Input))
		mu.Unlock()
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, 0, len(req.Input))
		for i := len(req.Input) - 1; i >= 0; i-- {
			num, _, _ := strings.Cut(req.Input[i], " ")
			n, _ := strconv.Atoi(num)
			data = append(data, item{i, []float32{float32(n)}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	e, err := NewEmbedder("", "m", WithBaseURL(srv.URL+"/v1"))
	if err != nil {
		t.Fatalf("NewEmbedder: %v", err)
	}
	return e, func() []int { mu.Lock(); defer mu.Unlock(); return sizes }
}

func TestEmbed_SplitsAtTheRequestLimits(t *testing.T) {
	for name, tc := range map[string]struct{ count, size, requests int }{
		"one request":     {2048, 10, 1},
		"too many inputs": {5000, 10, 3},
		"too many tokens": {40, 30_000, 4},
		"oversized input": {2, 400_000, 2},
	} {
		t.Run(name, func(t *testing.T) {
			e, sizes := embedServer(t)
			texts := make([]string, tc.count)
			for i := range texts {
				num := strconv.Itoa(i) + " "
				texts[i] = num + strings.Repeat("x", tc.size-len(num))
			}
			got, err := e.Embed(context.Background(), texts)
			if err != nil {
				t.Fatalf("Embed: %v", err)
			}
			if len(got) != len(texts) {
				t.Fatalf("got %d vectors, want %d", len(got), len(texts))
			}
			for i, v := range got {
				if len(v) != 1 || v[0] != float32(i) {
					t.Fatalf("vector %d = %v, out of order", i, v)
				}
			}
			if n := len(sizes()); n != tc.requests {
				t.Fatalf("sent %d requests (%v), want %d", n, sizes(), tc.requests)
			}
		})
	}
}

func TestEmbed_FailedBatchFailsTheCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"no"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	e, err := NewEmbedder("", "m", WithBaseURL(srv.URL+"/v1"))
	if err != nil {
		t.Fatalf("NewEmbedder: %v", err)
	}
	if got, err := e.Embed(context.Background(), make([]string, 5000)); err == nil || got != nil {
		t.Fatalf("got %d vectors, err %v; want none and an error", len(got), err)
	}
}
