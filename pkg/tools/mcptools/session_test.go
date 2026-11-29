package mcptools

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

var objectSchema = map[string]any{"type": "object"}

func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func okHandler(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return textResult("ok"), nil
}

// newServer returns a server exposing a no-op tool per name.
func newServer(opts *mcp.ServerOptions, names ...string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, opts)
	for _, n := range names {
		srv.AddTool(&mcp.Tool{Name: n, Description: "tool " + n, InputSchema: objectSchema}, okHandler)
	}
	return srv
}

// connect wires srv to a new Session over in-memory transports.
func connect(t *testing.T, srv *mcp.Server, opts ...Option) *Session {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	s, err := Connect(ctx, ct, opts...)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func names(ts []tools.Tool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Descriptor().Name)
	}
	return out
}

func TestConnect_RejectsBadInput(t *testing.T) {
	if _, err := Connect(context.Background(), nil); err == nil {
		t.Fatal("nil transport: want error")
	}
	both := &mcp.ClientOptions{
		CreateMessageHandler: func(context.Context, *mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
			return nil, nil
		},
		CreateMessageWithToolsHandler: func(context.Context, *mcp.CreateMessageWithToolsRequest) (*mcp.CreateMessageWithToolsResult, error) {
			return nil, nil
		},
	}
	ct, _ := mcp.NewInMemoryTransports()
	if _, err := Connect(context.Background(), ct, WithClientOptions(both)); err == nil {
		t.Fatal("both sampling handlers: want error, not a panic")
	}
}

func TestTools_Pagination(t *testing.T) {
	s := connect(t, newServer(&mcp.ServerOptions{PageSize: 2}, "a", "b", "c", "d", "e"))
	ts, err := s.Tools(context.Background())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if got := strings.Join(names(ts), ","); got != "a,b,c,d,e" {
		t.Fatalf("tools = %s, want a,b,c,d,e", got)
	}
}

func TestTools_MaxToolsIsFatal(t *testing.T) {
	s := connect(t, newServer(&mcp.ServerOptions{PageSize: 2}, "a", "b", "c", "d", "e"), WithLimits(Limits{MaxTools: 3}))
	ts, err := s.Tools(context.Background())
	if err == nil || ts != nil {
		t.Fatalf("Tools = %v, %v; want nil tools and an error", ts, err)
	}
	if !strings.Contains(err.Error(), "more than 3 tools") {
		t.Fatalf("error %q does not name the limit", err)
	}
}

// listStub replaces tools/list with a canned page.
func listStub(page *mcp.ListToolsResult) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				return page, nil
			}
			return next(ctx, method, req)
		}
	}
}

func TestTools_PaginationGuards(t *testing.T) {
	one := []*mcp.Tool{{Name: "x", InputSchema: objectSchema}}
	tests := []struct {
		name string
		page *mcp.ListToolsResult
		want string
	}{
		{"repeated cursor", &mcp.ListToolsResult{Tools: one, NextCursor: "same"}, "repeated"},
		{"empty non-final page", &mcp.ListToolsResult{NextCursor: "next"}, "empty non-final page"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newServer(nil)
			srv.AddReceivingMiddleware(listStub(tc.page))
			s := connect(t, srv, WithLimits(Limits{MaxTools: -1}))
			_, err := s.Tools(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestTools_SkipsBadToolsAndJoinsReasons(t *testing.T) {
	srv := newServer(nil, "good", "a.b", "a_b")
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if method == "tools/list" && err == nil {
				r := res.(*mcp.ListToolsResult)
				r.Tools = append(r.Tools,
					&mcp.Tool{Name: "listy", InputSchema: map[string]any{"type": "array"}},
					&mcp.Tool{Name: "wordy", Description: strings.Repeat("x", 200), InputSchema: objectSchema},
					&mcp.Tool{Name: "picky", InputSchema: map[string]any{"type": "object", "oneOf": []any{}}},
				)
			}
			return res, err
		}
	})
	s := connect(t, srv, WithLimits(Limits{MaxSchemaBytes: 100}))
	ts, err := s.Tools(context.Background())
	if got := strings.Join(names(ts), ","); got != "a_b,good" {
		t.Fatalf("tools = %s, want a_b,good (first of a colliding pair kept)", got)
	}
	if err == nil {
		t.Fatal("want joined error for skipped tools")
	}
	if rt := ts[0].(*remoteTool).remote; rt != "a.b" {
		t.Fatalf("surviving a_b maps to remote %q, want the first listed (a.b)", rt)
	}
	for _, want := range []string{`"listy"`, `"wordy"`, "MaxSchemaBytes", `both map to "a_b"`, `"picky"`, `top-level "oneOf"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %s", err, want)
		}
	}
}

func TestRegisterAll_PrefixAvoidsDuplicates(t *testing.T) {
	ctx := context.Background()
	reg := tools.NewRegistry()
	if err := connect(t, newServer(nil, "search")).RegisterAll(ctx, reg); err != nil {
		t.Fatalf("first RegisterAll: %v", err)
	}
	err := connect(t, newServer(nil, "search", "fetch")).RegisterAll(ctx, reg)
	if !errors.Is(err, tools.ErrDuplicateTool) {
		t.Fatalf("second RegisterAll err = %v, want ErrDuplicateTool", err)
	}
	if _, ok := reg.Get("fetch"); !ok {
		t.Fatal("valid tool from the second server was not registered")
	}
	if err := connect(t, newServer(nil, "search"), WithPrefix("web_")).RegisterAll(ctx, reg); err != nil {
		t.Fatalf("prefixed RegisterAll: %v", err)
	}
	if _, ok := reg.Get("web_search"); !ok {
		t.Fatal("web_search not registered")
	}
	if err := connect(t, newServer(nil)).RegisterAll(ctx, nil); err == nil {
		t.Fatal("nil registerer: want error")
	}
}

func TestTools_ApprovalDefault(t *testing.T) {
	for _, tc := range []struct {
		opts []Option
		want bool
	}{
		{nil, true},
		{[]Option{WithRequireApproval(false)}, false},
	} {
		ts, err := connect(t, newServer(nil, "x"), tc.opts...).Tools(context.Background())
		if err != nil {
			t.Fatalf("Tools: %v", err)
		}
		if got := ts[0].Descriptor().RequiresConfirmation; got != tc.want {
			t.Fatalf("RequiresConfirmation = %v, want %v", got, tc.want)
		}
	}
}

func TestClose_IdempotentAndFinal(t *testing.T) {
	s := connect(t, newServer(nil, "x"))
	first := s.Close()
	if second := s.Close(); fmt.Sprint(second) != fmt.Sprint(first) {
		t.Fatalf("Close twice: %v then %v", first, second)
	}
	_, err := s.Tools(context.Background())
	if !errors.Is(err, tools.ErrPermanent) {
		t.Fatalf("Tools after Close err = %v, want ErrPermanent", err)
	}
}

func TestClientVersion(t *testing.T) {
	if clientVersion() == "" {
		t.Fatal("clientVersion is empty")
	}
}

func TestTools_DefinitionBudget(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "big", Description: strings.Repeat("d", 70<<10), InputSchema: objectSchema}, okHandler)
	if _, err := connect(t, srv).Tools(context.Background()); err == nil || !strings.Contains(err.Error(), "MaxSchemaBytes") {
		t.Fatalf("default budget: err = %v, want MaxSchemaBytes rejection", err)
	}
	ts, err := connect(t, srv, WithLimits(Limits{MaxSchemaBytes: -1})).Tools(context.Background())
	if err != nil || len(ts) != 1 {
		t.Fatalf("unlimited budget: Tools = %v, %v", ts, err)
	}
}

// listHandler replaces tools/list with h.
func listHandler(h mcp.MethodHandler) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				return h(ctx, method, req)
			}
			return next(ctx, method, req)
		}
	}
}

func TestTools_NilOnlyPagesAreNotProgress(t *testing.T) {
	var page int
	srv := newServer(nil)
	srv.AddReceivingMiddleware(listHandler(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		page++
		return &mcp.ListToolsResult{Tools: []*mcp.Tool{nil}, NextCursor: "c" + strconv.Itoa(page)}, nil
	}))
	s := connect(t, srv, WithLimits(Limits{MaxTools: -1}))
	if _, err := s.Tools(context.Background()); err == nil || !strings.Contains(err.Error(), "empty non-final page") {
		t.Fatalf("err = %v, want empty non-final page", err)
	}
}

func TestTools_ListErrorIsBounded(t *testing.T) {
	srv := newServer(nil)
	srv.AddReceivingMiddleware(listHandler(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: strings.Repeat("y", 10_000)}
	}))
	s := connect(t, srv, WithLimits(Limits{MaxResultBytes: 100}))
	_, err := s.Tools(context.Background())
	if err == nil || len(err.Error()) > 300 || !strings.Contains(err.Error(), "[truncated:") {
		t.Fatalf("list error not bounded: %d bytes", len(fmt.Sprint(err)))
	}
}

func TestClose_AbortsInFlightListing(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := newServer(nil)
	srv.AddReceivingMiddleware(listHandler(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
		close(started)
		select {
		case <-ctx.Done():
		case <-release:
		}
		return &mcp.ListToolsResult{}, nil
	}))
	s := connect(t, srv)
	t.Cleanup(func() { close(release) }) // runs before the session cleanups
	errc := make(chan error, 1)
	go func() {
		_, err := s.Tools(context.Background())
		errc <- err
	}()
	<-started
	go s.Close()
	select {
	case err := <-errc:
		if !errors.Is(err, tools.ErrPermanent) {
			t.Fatalf("in-flight Tools err = %v, want ErrPermanent", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Tools did not return after Close")
	}
}

func TestTools_ArrayWithoutItemsIsFixedNotSkipped(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "tag", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"tags": map[string]any{"type": "array"}},
	}}, okHandler)
	ts, err := connect(t, srv).Tools(context.Background())
	if err != nil || len(ts) != 1 {
		t.Fatalf("Tools = %v, %v; want the tool kept", ts, err)
	}
	p := ts[0].Descriptor().Parameters
	if !strings.Contains(string(p.Raw), `"tags":{"items":{},"type":"array"}`) {
		t.Fatalf("Raw = %s, want items inserted", p.Raw)
	}
	if _, ok := p.Properties["tags"].(map[string]any)["items"]; !ok {
		t.Fatalf("derived Properties not consistent with Raw: %v", p.Properties)
	}
}
