package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// callPerMessage asks for the shell tool once per user message, with that
// message as the command, then answers.
type callPerMessage struct{}

func (callPerMessage) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, _ chan<- agent.StreamEvent) (agent.LLMResult, error) {
	last := msgs[len(msgs)-1]
	if last.Role == "tool" {
		return agent.LLMResult{Content: "result: " + last.Content}, nil
	}
	args, err := json.Marshal(map[string]string{"command": last.Content})
	return agent.LLMResult{ToolCalls: []agent.PendingToolCall{{ID: "c1", Name: "shell", ArgsJSON: string(args)}}}, err
}

type client struct {
	t   *testing.T
	ctx context.Context
	url string
}

func newClient(t *testing.T) client {
	t.Helper()
	reg := tools.NewRegistry()
	if err := reg.Register(shellTool{}); err != nil {
		t.Fatal(err)
	}
	loop := agent.NewAgentLoop(history.NewInMemSessionManager("sys"), reg, callPerMessage{})
	broker := newApprovalBroker()
	loop.ConfirmHITL = confirmOver(broker)
	mux := http.NewServeMux()
	mux.HandleFunc("/chat", chatHandler(loop))
	mux.HandleFunc("/approve", approveHandler(broker))
	srv := httptest.NewServer(mux)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(func() { cancel(); srv.Close() })
	return client{t, ctx, srv.URL}
}

func (c client) post(path, body string) *http.Response {
	c.t.Helper()
	req, err := http.NewRequestWithContext(c.ctx, http.MethodPost, c.url+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp
}

// chat runs one message and approves what it asks for, calling asked first.
// It returns the commands it was asked about.
func (c client) chat(message string, asked func()) (commands []string) {
	c.t.Helper()
	resp := c.post("/chat", `{"session_id":"s","message":"`+message+`"}`)
	defer func() { _ = resp.Body.Close() }()
	done := false
	for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev agent.StreamEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			c.t.Fatalf("frame %s: %v", data, err)
		}
		switch p := ev.Payload.(type) {
		case agent.ActionRequiredEvent:
			commands = append(commands, p.Args)
			asked()
			answer := c.post("/approve", `{"id":"`+p.ID+`","approved":true}`)
			_ = answer.Body.Close()
			if answer.StatusCode != http.StatusOK {
				c.t.Fatalf("approve: status = %d", answer.StatusCode)
			}
		case agent.HITLDeniedEvent, agent.ErrorEvent:
			c.t.Fatalf("unexpected %+v", p)
		case agent.DoneEvent:
			done = true
		}
	}
	if !done {
		c.t.Fatal("the stream ended without a done event")
	}
	return commands
}

// The flow of the README: read the ID from the chat stream, post the answer,
// and the run goes on.
func TestChat_ApprovalIDReachesTheClient(t *testing.T) {
	if got := newClient(t).chat("ls", func() {}); len(got) != 1 || got[0] != `{"command":"ls"}` {
		t.Fatalf("asked about %q, want one ls", got)
	}
}

// Another chat on the same session, open or already gone, does not take the
// approvals of a run in progress.
func TestChat_SecondChatOnTheSession(t *testing.T) {
	c := newClient(t)
	got := c.chat("first", func() {
		// The second chat waits for the session; its client leaves meanwhile.
		ctx, cancel := context.WithTimeout(c.ctx, 100*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/chat", strings.NewReader(`{"session_id":"s","message":"second"}`))
		if err != nil {
			t.Error(err)
			return
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	})
	if len(got) != 1 || got[0] != `{"command":"first"}` {
		t.Fatalf("first chat asked about %q", got)
	}
	if got := c.chat("third", func() {}); len(got) != 1 || got[0] != `{"command":"third"}` {
		t.Fatalf("a later chat asked about %q", got)
	}
}
