package mcptools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// oneTool connects to a server exposing a single tool named remote.
func oneTool(t *testing.T, remote string, h mcp.ToolHandler, opts ...Option) (*Session, tools.Tool) {
	t.Helper()
	srv := newServer(nil)
	srv.AddTool(&mcp.Tool{Name: remote, InputSchema: objectSchema}, h)
	s := connect(t, srv, opts...)
	ts, err := s.Tools(context.Background())
	if err != nil || len(ts) != 1 {
		t.Fatalf("Tools = %v, %v", ts, err)
	}
	return s, ts[0]
}

// blockingTool exposes a tool that signals started and blocks until its ctx
// ends or the test finishes (a server does not cancel handlers when the
// client disconnects, and ServerSession.Close waits for them).
func blockingTool(t *testing.T) (*Session, tools.Tool, <-chan struct{}) {
	started, release := make(chan struct{}), make(chan struct{})
	s, tool := oneTool(t, "slow", func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(started)
		select {
		case <-ctx.Done():
		case <-release:
		}
		return textResult("late"), nil
	})
	t.Cleanup(func() { close(release) }) // runs before the session cleanups
	return s, tool, started
}

func TestExecute_ArgsAndWireName(t *testing.T) {
	var gotName, gotArgs string
	_, tool := oneTool(t, "a.b", func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		gotName, gotArgs = req.Params.Name, string(req.Params.Arguments)
		return textResult("ok"), nil
	}, WithPrefix("p_"))
	if n := tool.Descriptor().Name; n != "p_a_b" {
		t.Fatalf("model-facing name = %q, want p_a_b", n)
	}
	ctx := context.Background()
	for _, tc := range []struct{ in, want string }{{"", "{}"}, {"  ", "{}"}, {" null ", "{}"}, {`{"x":1}`, `{"x":1}`}} {
		res, err := tool.Execute(ctx, tc.in)
		if err != nil || res.Text != "ok" {
			t.Fatalf("Execute(%q) = %v, %v", tc.in, res, err)
		}
		if gotName != "a.b" || gotArgs != tc.want {
			t.Fatalf("server got name=%q args=%q, want a.b %s", gotName, gotArgs, tc.want)
		}
	}
	for _, bad := range []string{"[1]", "nul", "{", `{"x":1} x`} {
		if _, err := tool.Execute(ctx, bad); !errors.Is(err, tools.ErrUser) {
			t.Fatalf("Execute(%q) err = %v, want ErrUser", bad, err)
		}
	}
}

func TestExecute_CallerCancelIsNotPermanent(t *testing.T) {
	_, tool, started := blockingTool(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	_, err := tool.Execute(ctx, "{}")
	if !errors.Is(err, context.Canceled) || errors.Is(err, tools.ErrPermanent) {
		t.Fatalf("err = %v, want context.Canceled and not ErrPermanent", err)
	}
}

func TestExecute_AfterCloseIsPermanent(t *testing.T) {
	s, tool := oneTool(t, "x", okHandler)
	s.Close()
	_, err := tool.Execute(context.Background(), "{}")
	if !errors.Is(err, tools.ErrPermanent) || strings.Count(err.Error(), "mcptools:") != 1 {
		t.Fatalf("err = %v, want one-prefix ErrPermanent", err)
	}
}

func TestNewRemoteTool_ClipsLabel(t *testing.T) {
	srv := newServer(nil)
	srv.AddTool(&mcp.Tool{Name: "x", Title: strings.Repeat("é", 300), InputSchema: objectSchema}, okHandler)
	ts, err := connect(t, srv).Tools(context.Background())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if n := utf8.RuneCountInString(ts[0].Descriptor().Display.Label); n != maxLabelRunes {
		t.Fatalf("label runes = %d, want %d", n, maxLabelRunes)
	}
}

func TestNewRemoteTool_MapsReadOnlyHint(t *testing.T) {
	srv := newServer(nil)
	srv.AddTool(&mcp.Tool{Name: "lookup", InputSchema: objectSchema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, okHandler)
	srv.AddTool(&mcp.Tool{Name: "write", InputSchema: objectSchema}, okHandler)
	ts, err := connect(t, srv).Tools(context.Background())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	for _, tool := range ts {
		d := tool.Descriptor()
		if want := strings.HasSuffix(d.Name, "lookup"); d.ReadOnly != want {
			t.Fatalf("%s: ReadOnly = %v, want %v", d.Name, d.ReadOnly, want)
		}
		if !d.RequiresConfirmation {
			t.Fatalf("%s: readOnlyHint must never relax the approval gate", d.Name)
		}
	}
}

func TestExecute_CloseAbortsInFlight(t *testing.T) {
	s, tool, started := blockingTool(t)
	errc := make(chan error, 1)
	go func() {
		_, err := tool.Execute(context.Background(), "{}")
		errc <- err
	}()
	<-started
	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	deadline := time.After(5 * time.Second)
	select {
	case err := <-errc:
		if !errors.Is(err, tools.ErrPermanent) {
			t.Fatalf("in-flight err = %v, want ErrPermanent", err)
		}
	case <-deadline:
		t.Fatal("Execute did not return after Close")
	}
	select {
	case <-closed:
	case <-deadline:
		t.Fatal("Close did not return")
	}
}

func TestExecute_Concurrent(t *testing.T) {
	_, tool := oneTool(t, "echo", func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return textResult(string(req.Params.Arguments)), nil
	})
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := range 32 {
		wg.Go(func() {
			args := `{"i":` + strconv.Itoa(i) + `}`
			res, err := tool.Execute(context.Background(), args)
			if err != nil || res.Text != args {
				errs <- errors.New("call " + args + " got " + res.Text)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestExecute_RPCErrors(t *testing.T) {
	huge := strings.Repeat("y", 10_000)
	tests := []struct {
		name string
		code int64
		want error
	}{
		{"invalid params", jsonrpc.CodeInvalidParams, tools.ErrUser},
		{"method not found", jsonrpc.CodeMethodNotFound, tools.ErrPermanent},
		{"other", jsonrpc.CodeInternalError, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, tool := oneTool(t, "x", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return nil, &jsonrpc.Error{Code: tc.code, Message: huge}
			}, WithLimits(Limits{MaxResultBytes: 100}))
			_, err := tool.Execute(context.Background(), "{}")
			if err == nil {
				t.Fatal("want error")
			}
			if got := tools.ClassifyError(err); got != tc.want {
				t.Fatalf("class = %v, want %v (err %v)", got, tc.want, err)
			}
			var rpc *jsonrpc.Error
			if !errors.As(err, &rpc) || rpc.Code != tc.code {
				t.Fatalf("errors.As jsonrpc.Error = %v", rpc)
			}
			if len(err.Error()) > 300 || !strings.Contains(err.Error(), "[truncated:") {
				t.Fatalf("error text not bounded: %d bytes", len(err.Error()))
			}
		})
	}
}

func TestExecute_RemovedToolIsUserError(t *testing.T) {
	srv := newServer(nil, "gone")
	s := connect(t, srv)
	ts, _ := s.Tools(context.Background())
	srv.RemoveTools("gone")
	if _, err := ts[0].Execute(context.Background(), "{}"); !errors.Is(err, tools.ErrUser) {
		t.Fatalf("err = %v, want ErrUser (unknown tool is -32602)", err)
	}
}

func TestClassifyCallErr_FallbackIsBoundedAndKeepsChain(t *testing.T) {
	s := &Session{cfg: config{limits: Limits{MaxResultBytes: 50}}}
	s.life, s.cancel = context.WithCancel(context.Background())
	defer s.cancel()
	tool := &remoteTool{s: s, desc: tools.ToolDescriptor{Name: "x"}}
	cause := fmt.Errorf("transport: %s: %w", strings.Repeat("q", 10_000), io.ErrUnexpectedEOF)
	err := tool.classifyCallErr(context.Background(), cause)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("chain lost: %v", err)
	}
	if len(err.Error()) > 100 || !strings.HasPrefix(err.Error(), "mcptools: x: transport: ") {
		t.Fatalf("fallback error not bounded: %d bytes", len(err.Error()))
	}
	if tools.ClassifyError(err) != nil {
		t.Fatalf("fallback error classified as %v", tools.ClassifyError(err))
	}
}

func TestExecute_IsErrorTextIsBounded(t *testing.T) {
	_, tool := oneTool(t, "x", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		r := textResult(strings.Repeat("z", 10_000))
		r.IsError = true
		return r, nil
	}, WithLimits(Limits{MaxResultBytes: 100}))
	_, err := tool.Execute(context.Background(), "{}")
	if err == nil || len(err.Error()) > 200 || !strings.Contains(err.Error(), "[truncated:") {
		t.Fatalf("isError err not bounded: %v", err)
	}
}

// scriptLLM calls one tool, then answers.
type scriptLLM struct{ calls int }

func (p *scriptLLM) GenerateStream(_ context.Context, _ []history.Message, _ *tools.Registry, ch chan<- agent.StreamEvent) (agent.LLMResult, error) {
	p.calls++
	if p.calls == 1 {
		return agent.LLMResult{ToolCalls: []agent.PendingToolCall{{ID: "c1", Name: "srv_act", ArgsJSON: "{}"}}}, nil
	}
	ch <- agent.Event(agent.ContentEvent{Text: "done"})
	return agent.LLMResult{Content: "done"}, nil
}

func TestHITL_GatesRemoteCalls(t *testing.T) {
	tests := []struct {
		name      string
		hitl      bool
		approve   bool
		wantCalls int32
	}{
		{"deny", true, false, 0},
		{"approve", true, true, 1},
		{"no ConfirmHITL auto-denies", false, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var serverCalls atomic.Int32
			srv := newServer(nil)
			srv.AddTool(&mcp.Tool{Name: "act", InputSchema: objectSchema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				serverCalls.Add(1)
				return textResult("acted"), nil
			})
			reg := tools.NewRegistry()
			if err := connect(t, srv, WithPrefix("srv_")).RegisterAll(context.Background(), reg); err != nil {
				t.Fatalf("RegisterAll: %v", err)
			}
			var asked atomic.Int32
			var opts []agent.Option
			if tc.hitl {
				opts = append(opts, agent.WithHITL(func(context.Context, string, string) bool {
					asked.Add(1)
					return tc.approve
				}, 0))
			}
			loop := agent.New(history.NewInMemSessionManager("sys"), reg, &scriptLLM{}, opts...)
			if _, err := loop.RunIteration(context.Background(), "s1", "go"); err != nil {
				t.Fatalf("RunIteration: %v", err)
			}
			if got := serverCalls.Load(); got != tc.wantCalls {
				t.Fatalf("server calls = %d, want %d", got, tc.wantCalls)
			}
			if tc.hitl && asked.Load() != 1 {
				t.Fatalf("ConfirmHITL called %d times, want 1", asked.Load())
			}
		})
	}
}
