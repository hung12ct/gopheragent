package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

const (
	defaultMaxResultBytes = 256 << 10
	defaultMaxTools       = 512
	defaultMaxSchemaBytes = 64 << 10

	modulePath = "github.com/hung12ct/gopheragent"
)

// Limits bounds what a server can push into the agent. A zero field takes
// its default; a negative field disables that bound.
type Limits struct {
	// MaxResultBytes caps the result text of one call (default 256 KiB).
	// Longer text is cut on a rune boundary and a short truncation marker
	// is appended on top of the cap. Error text from the server is bounded
	// the same way.
	MaxResultBytes int
	// MaxTools caps how many tools the server may list (default 512).
	// Exceeding it fails the whole listing.
	MaxTools int
	// MaxSchemaBytes caps the per-tool definition bytes: description plus
	// encoded input schema (default 64 KiB). A tool over the budget is
	// skipped.
	MaxSchemaBytes int
}

func (l Limits) withDefaults() Limits {
	l.MaxResultBytes = orDefault(l.MaxResultBytes, defaultMaxResultBytes)
	l.MaxTools = orDefault(l.MaxTools, defaultMaxTools)
	l.MaxSchemaBytes = orDefault(l.MaxSchemaBytes, defaultMaxSchemaBytes)
	return l
}

func orDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

type config struct {
	prefix          string
	requireApproval bool
	limits          Limits
	clientOpts      *mcp.ClientOptions
}

// Option configures a Session at Connect.
type Option func(*config)

// WithPrefix prepends p to every tool name the model sees. The server still
// receives its own tool name on the wire.
func WithPrefix(p string) Option {
	return func(c *config) { c.prefix = p }
}

// WithRequireApproval sets RequiresConfirmation on every remote tool
// (default true). See the package doc before turning it off.
func WithRequireApproval(b bool) Option {
	return func(c *config) { c.requireApproval = b }
}

// WithLimits overrides the default Limits.
func WithLimits(l Limits) Option {
	return func(c *config) { c.limits = l }
}

// WithClientOptions passes options to the underlying MCP client, for example
// KeepAlive or ToolListChangedHandler. Connect copies o.
func WithClientOptions(o *mcp.ClientOptions) Option {
	return func(c *config) { c.clientOpts = o }
}

// Session is a connection to one MCP server. It is safe for concurrent use;
// the tools it returns share it and fail once it is closed.
type Session struct {
	cs  *mcp.ClientSession
	cfg config
	// life is cancelled by Close. It carries no request values; it exists
	// only so Close can abort in-flight calls (see scoped).
	life      context.Context
	cancel    context.CancelFunc
	closeOnce func() error
}

// Connect performs the MCP handshake over t and returns a Session. ctx bounds
// the handshake only.
func Connect(ctx context.Context, t mcp.Transport, opts ...Option) (*Session, error) {
	if t == nil {
		return nil, errors.New("mcptools: connect: nil transport")
	}
	cfg := config{requireApproval: true}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	cfg.limits = cfg.limits.withDefaults()
	if co := cfg.clientOpts; co != nil && co.CreateMessageHandler != nil && co.CreateMessageWithToolsHandler != nil {
		return nil, errors.New("mcptools: connect: set only one of CreateMessageHandler and CreateMessageWithToolsHandler")
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "gopheragent", Version: clientVersion()}, cfg.clientOpts)
	cs, err := client.Connect(ctx, t, nil)
	if err != nil {
		return nil, fmt.Errorf("mcptools: connect: %w", err)
	}
	s := &Session{cs: cs, cfg: cfg}
	s.life, s.cancel = context.WithCancel(context.Background())
	s.closeOnce = sync.OnceValue(s.close)
	return s, nil
}

// clientVersion reports this module's version from the build info, or "dev".
var clientVersion = sync.OnceValue(func() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	v := ""
	if bi.Main.Path == modulePath {
		v = bi.Main.Version
	}
	for _, d := range bi.Deps {
		if d.Path == modulePath {
			v = d.Version
		}
	}
	if v == "" || v == "(devel)" {
		return "dev"
	}
	return v
})

// Close aborts in-flight calls and closes the connection. It is idempotent;
// every call returns the first result.
func (s *Session) Close() error { return s.closeOnce() }

func (s *Session) close() error {
	s.cancel()
	if err := s.cs.Close(); err != nil {
		return fmt.Errorf("mcptools: close: %w", err)
	}
	return nil
}

// Tools lists the server's tools and adapts them. A tool that cannot be
// adapted (bad name, non-object schema, over Limits.MaxSchemaBytes, or a name
// that collides with an earlier tool after sanitizing) is skipped: Tools then
// returns the valid tools together with an errors.Join of the reasons.
// Listing failures and Limits.MaxTools overflow return nil tools.
func (s *Session) Tools(ctx context.Context) ([]tools.Tool, error) {
	remote, err := s.listRemote(ctx)
	if err != nil {
		return nil, err
	}
	return s.buildTools(remote)
}

// RegisterAll registers every valid tool from Tools into reg. Like Tools, it
// registers what it can and returns the joined reasons for anything it could
// not (including Register failures such as tools.ErrDuplicateTool).
func (s *Session) RegisterAll(ctx context.Context, reg tools.Registerer) error {
	if reg == nil {
		return errors.New("mcptools: register all: nil registerer")
	}
	ts, err := s.Tools(ctx)
	errs := []error{err}
	for _, t := range ts {
		if rerr := reg.Register(t); rerr != nil {
			errs = append(errs, fmt.Errorf("mcptools: register all: %w", rerr))
		}
	}
	return errors.Join(errs...)
}

// scoped derives a ctx that is also cancelled when the session closes.
func (s *Session) scoped(ctx context.Context) (context.Context, func()) {
	c, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.life, cancel)
	return c, func() {
		stop()
		cancel()
	}
}

func (s *Session) listRemote(ctx context.Context) ([]*mcp.Tool, error) {
	if s.life.Err() != nil {
		return nil, errSessionClosed
	}
	ctx, done := s.scoped(ctx)
	defer done()
	maxTools := s.cfg.limits.MaxTools
	var (
		out    []*mcp.Tool
		seen   map[string]struct{}
		params mcp.ListToolsParams
	)
	for {
		res, err := s.cs.ListTools(ctx, &params)
		if err != nil {
			if s.life.Err() != nil {
				return nil, errSessionClosed
			}
			return nil, boundErr("mcptools: list tools", err, s.cfg.limits.MaxResultBytes)
		}
		n := len(out)
		for _, t := range res.Tools {
			if t != nil {
				out = append(out, t)
			}
		}
		if maxTools >= 0 && len(out) > maxTools {
			return nil, fmt.Errorf("mcptools: server lists more than %d tools (Limits.MaxTools)", maxTools)
		}
		if res.NextCursor == "" {
			return out, nil
		}
		if len(out) == n { // nil entries do not count as progress
			return nil, errors.New("mcptools: list tools: server returned an empty non-final page")
		}
		if _, dup := seen[res.NextCursor]; dup {
			return nil, errors.New("mcptools: list tools: server repeated a pagination cursor")
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		seen[res.NextCursor] = struct{}{}
		params.Cursor = res.NextCursor
	}
}

func (s *Session) buildTools(remote []*mcp.Tool) ([]tools.Tool, error) {
	out := make([]tools.Tool, 0, len(remote))
	seen := make(map[string]string, len(remote)) // sanitized -> remote name
	var errs []error
	for _, rt := range remote {
		t, err := s.newRemoteTool(rt)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prev, dup := seen[t.desc.Name]; dup {
			errs = append(errs, fmt.Errorf("mcptools: tools %q and %q both map to %q; skipped %q", prev, rt.Name, t.desc.Name, rt.Name))
			continue
		}
		seen[t.desc.Name] = rt.Name
		out = append(out, t)
	}
	return out, errors.Join(errs...)
}

func (s *Session) call(ctx context.Context, name string, args json.RawMessage) (*mcp.CallToolResult, error) {
	if s.life.Err() != nil {
		return nil, errSessionClosed
	}
	ctx, done := s.scoped(ctx)
	defer done()
	return s.cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}
