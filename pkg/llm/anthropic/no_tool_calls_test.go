package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/toolsfake"
)

// requestToolChoice sends one request with a tool declared and returns its
// tool_choice and tool count from the wire.
func requestToolChoice(t *testing.T, ctx context.Context) (json.RawMessage, int) {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range textStream("ok", "end_turn") {
			fmt.Fprint(w, f)
		}
	}))
	t.Cleanup(srv.Close)
	client := anthropic.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(srv.URL+"/"))
	p := &Provider{client: &client, model: anthropic.Model("claude-test"), MaxTokens: 1024}
	reg := tools.NewRegistry()
	reg.Register(toolsfake.NewTool("lookup").WithSchema(plainSchema))
	if _, err := p.GenerateStream(ctx, []history.Message{{Role: "user", Content: "hi"}}, reg, make(chan agent.StreamEvent, 64)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req struct {
		ToolChoice json.RawMessage   `json:"tool_choice"`
		Tools      []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return req.ToolChoice, len(req.Tools)
}

// WithNoToolCalls forbids calls with tool_choice none while the tools stay
// declared, so the cached prefix is unchanged.
func TestGenerateStream_NoToolCalls(t *testing.T) {
	choice, n := requestToolChoice(t, agent.WithNoToolCalls(context.Background()))
	if string(choice) != `{"type":"none"}` || n != 1 {
		t.Fatalf("tool_choice = %s with %d tools, want none with the tool still declared", choice, n)
	}
	if choice, _ := requestToolChoice(t, context.Background()); choice != nil {
		t.Fatalf("tool_choice = %s on a normal call, want it unset", choice)
	}
}
