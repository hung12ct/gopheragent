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
// message as the command, then answers. beforeCall, when set, runs first.
type callPerMessage struct{ beforeCall func(message string) }

func (p callPerMessage) GenerateStream(_ context.Context, msgs []history.Message, _ *tools.Registry, _ chan<- agent.StreamEvent) (agent.LLMResult, error) {
	last := msgs[len(msgs)-1]
	if last.Role == "tool" {
		return agent.LLMResult{Content: "result: " + last.Content}, nil
	}
	if p.beforeCall != nil {
		p.beforeCall(last.Content)
	}
	args, err := json.Marshal(map[string]string{"command": last.Content})
	return agent.LLMResult{ToolCalls: []agent.PendingToolCall{{ID: "c1", Name: "shell", ArgsJSON: string(args)}}}, err
}

type client struct {
	t   *testing.T
	ctx context.Context
	url string

	cancel context.CancelFunc
}

func newClient(t *testing.T, beforeCall func(message string)) client {
	t.Helper()
	reg := tools.NewRegistry()
	if err := reg.Register(shellTool{}); err != nil {
		t.Fatal(err)
	}
	loop := agent.NewAgentLoop(history.NewInMemSessionManager("sys"), reg, callPerMessage{beforeCall})
	broker := newApprovalBroker()
	loop.ConfirmHITL = confirmOver(broker)
	mux := http.NewServeMux()
	mux.HandleFunc("/chat", chatHandler(loop))
	mux.HandleFunc("/approve", approveHandler(broker))
	srv := httptest.NewServer(mux)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(func() { cancel(); srv.Close() })
	return client{t, ctx, srv.URL, cancel}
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

// chat runs one message, approves what it asks for, and returns the commands
// it was asked about.
func (c client) chat(message string) (commands []string) {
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
	if got := newClient(t, nil).chat("ls"); len(got) != 1 || got[0] != `{"command":"ls"}` {
		t.Fatalf("asked about %q, want one ls", got)
	}
}

// A second chat that opens on the session before the first one asks does not
// take its approval, whether its client stays or leaves.
func TestChat_SecondChatOnTheSession(t *testing.T) {
	for name, leaves := range map[string]bool{"stays": false, "leaves": true} {
		t.Run(name, func(t *testing.T) {
			var c client
			second := make(chan struct{})
			c = newClient(t, func(message string) {
				if message != "first" {
					return
				}
				ctx, cancel := context.WithCancel(c.ctx)
				go func() {
					defer close(second)
					defer cancel()
					req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/chat", strings.NewReader(`{"session_id":"s","message":"second"}`))
					if resp, err := http.DefaultClient.Do(req); err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}()
				time.Sleep(100 * time.Millisecond) // let the second chat reach the server
				if leaves {
					cancel()
					<-second
					time.Sleep(50 * time.Millisecond) // and its handler return
				}
			})
			got := c.chat("first")
			c.cancel() // ends a second chat that stayed
			<-second
			if len(got) != 1 || got[0] != `{"command":"first"}` {
				t.Fatalf("first chat asked about %q", got)
			}
		})
	}
}
