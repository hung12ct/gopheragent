package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/toolsfake"
	"google.golang.org/genai"
)

// captureRequest runs GenerateStream against a stub server and returns the
// decoded request body.
func captureRequest(t *testing.T, ctx context.Context, memory []history.Message, reg *tools.Registry) geminiRequest {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\r\n\r\n")
	}))
	t.Cleanup(srv.Close)
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	p := &Provider{client: client, model: "gemini-test"}
	if _, err := p.GenerateStream(ctx, memory, reg, make(chan agent.StreamEvent, 16)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req geminiRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return req
}

type geminiPart struct {
	Text             string          `json:"text"`
	FunctionResponse json.RawMessage `json:"functionResponse"`
}

type geminiRequest struct {
	ToolConfig *struct {
		FunctionCallingConfig struct {
			Mode string `json:"mode"`
		} `json:"functionCallingConfig"`
	} `json:"toolConfig"`
	Tools             []json.RawMessage `json:"tools"`
	SystemInstruction struct {
		Parts []geminiPart `json:"parts"`
	} `json:"systemInstruction"`
	Contents []struct {
		Role  string       `json:"role"`
		Parts []geminiPart `json:"parts"`
	} `json:"contents"`
}

// Every leading system message reaches the system instruction (keeping only
// the last once let a hint replace the prompt). A system message after the
// conversation started stays in place as user text: hoisting it would move
// it before the turns it follows and change the cached prefix. Verified
// against the live API: the model follows such a note, and accepts it in
// the same user turn as function responses.
func TestGenerateStream_SystemMessagesStayInPlace(t *testing.T) {
	req := captureRequest(t, context.Background(), []history.Message{
		{Role: "system", Content: "you are a travel agent"},
		{Role: "system", Content: "be brief"},
		{Role: "user", Content: "hi"},
		{Role: "system", Content: "wrap up now"},
		{Role: "system", Content: "  "}, // blank: dropped
	}, nil)
	var sys []string
	for _, part := range req.SystemInstruction.Parts {
		sys = append(sys, part.Text)
	}
	if want := []string{"you are a travel agent", "be brief"}; fmt.Sprint(sys) != fmt.Sprint(want) {
		t.Fatalf("systemInstruction parts = %q, want %q", sys, want)
	}
	if len(req.Contents) != 1 || len(req.Contents[0].Parts) != 2 {
		t.Fatalf("contents = %+v, want one user turn with the message and the note", req.Contents)
	}
	if got := req.Contents[0].Parts[1].Text; got != "<system>\nwrap up now\n</system>" {
		t.Fatalf("late system message = %q", got)
	}
}

// A round's function responses go out as one user turn, as the API
// documents for parallel calls.
func TestGenerateStream_ParallelResultsShareOneTurn(t *testing.T) {
	req := captureRequest(t, context.Background(), []history.Message{
		{Role: "user", Content: "weather in Paris and London?"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "get_weather", Name: "get_weather", Arguments: `{"city":"Paris"}`}, {ID: "get_weather#2", Name: "get_weather", Arguments: `{"city":"London"}`}}},
		{Role: "tool", ToolCallID: "get_weather", Content: "18C"},
		{Role: "tool", ToolCallID: "get_weather#2", Content: "16C"},
	}, nil)
	if len(req.Contents) != 3 {
		t.Fatalf("contents = %d, want user, model, one user turn of results", len(req.Contents))
	}
	last := req.Contents[2]
	if last.Role != "user" || len(last.Parts) != 2 || last.Parts[0].FunctionResponse == nil || last.Parts[1].FunctionResponse == nil {
		t.Fatalf("results turn = %+v, want both function responses in one user turn", last)
	}
}

// WithNoToolCalls forbids calls with function-calling mode NONE while the
// tools stay declared, so the cached prefix is unchanged. Verified against
// the live API: after a round of function responses the model answers in
// text under NONE.
func TestGenerateStream_NoToolCalls(t *testing.T) {
	reg := tools.NewRegistry()
	reg.Register(toolsfake.NewTool("lookup"))
	msgs := []history.Message{{Role: "user", Content: "hi"}}
	req := captureRequest(t, agent.WithNoToolCalls(context.Background()), msgs, reg)
	if req.ToolConfig == nil || req.ToolConfig.FunctionCallingConfig.Mode != "NONE" || len(req.Tools) != 1 {
		t.Fatalf("toolConfig = %+v with %d tools, want mode NONE with the tool still declared", req.ToolConfig, len(req.Tools))
	}
	if req := captureRequest(t, context.Background(), msgs, reg); req.ToolConfig != nil {
		t.Fatalf("toolConfig = %+v on a normal call, want it unset", req.ToolConfig)
	}
}
