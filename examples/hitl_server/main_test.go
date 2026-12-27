package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// oneCall asks for the shell tool once, then answers.
type oneCall struct{}

func (oneCall) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, _ chan<- agent.StreamEvent) (agent.LLMResult, error) {
	if last := msgs[len(msgs)-1]; last.Role == "tool" {
		return agent.LLMResult{Content: "result: " + last.Content}, nil
	}
	return agent.LLMResult{ToolCalls: []agent.PendingToolCall{{ID: "c1", Name: "shell", ArgsJSON: `{"command":"ls"}`}}}, nil
}

// The flow of the README: read the ID from the chat stream, post the answer,
// and the run goes on.
func TestChat_ApprovalIDReachesTheClient(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Register(shellTool{}); err != nil {
		t.Fatal(err)
	}
	loop := agent.NewAgentLoop(history.NewInMemSessionManager("sys"), reg, oneCall{})
	broker := newApprovalBroker()
	streams := &sessionStreams{open: make(map[string]chan<- agent.StreamEvent)}
	loop.ConfirmHITL = confirmOver(broker, streams)
	mux := http.NewServeMux()
	mux.HandleFunc("/chat", chatHandler(loop, streams))
	mux.HandleFunc("/approve", approveHandler(broker))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	post := func(path, body string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	chat := post("/chat", `{"session_id":"s","message":"run ls"}`)
	defer func() { _ = chat.Body.Close() }()

	asked, done := 0, false
	for sc := bufio.NewScanner(chat.Body); sc.Scan(); {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev agent.StreamEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("frame %s: %v", data, err)
		}
		switch p := ev.Payload.(type) {
		case agent.ActionRequiredEvent:
			asked++
			resp := post("/approve", `{"id":"`+p.ID+`","approved":true}`)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || p.Tool != "shell" {
				t.Fatalf("status = %d, event = %+v", resp.StatusCode, p)
			}
		case agent.HITLDeniedEvent, agent.ErrorEvent:
			t.Fatalf("unexpected %+v", p)
		case agent.DoneEvent:
			done = true
		}
	}
	if asked != 1 || !done {
		t.Fatalf("asked %d times, done = %v; want once and done", asked, done)
	}
}
