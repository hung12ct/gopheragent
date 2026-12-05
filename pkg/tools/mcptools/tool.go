package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

// maxLabelRunes caps the server-supplied display label.
const maxLabelRunes = 128

// errSessionClosed is returned for any use of a closed Session.
var errSessionClosed = fmt.Errorf("mcptools: session closed: %w", tools.ErrPermanent)

// emptyArgs is sent for a call with no arguments. Read-only.
var emptyArgs = json.RawMessage("{}")

// remoteTool is one server tool. It is immutable after construction.
type remoteTool struct {
	s      *Session
	remote string // name on the wire
	desc   tools.ToolDescriptor
}

func (s *Session) newRemoteTool(rt *mcp.Tool) (*remoteTool, error) {
	name, err := toolName(s.cfg.prefix, rt.Name)
	if err != nil {
		return nil, err
	}
	schema, err := normalizeSchema(rt.Name, rt.InputSchema)
	if err != nil {
		return nil, err
	}
	if limit := s.cfg.limits.MaxSchemaBytes; limit >= 0 && len(rt.Description)+len(schema.Raw) > limit {
		return nil, fmt.Errorf("mcptools: tool %q: definition is %d bytes, over Limits.MaxSchemaBytes (%d)",
			rt.Name, len(rt.Description)+len(schema.Raw), limit)
	}
	label := rt.Title
	if label == "" && rt.Annotations != nil {
		label = rt.Annotations.Title
	}
	if label == "" {
		label = rt.Name
	}
	label = clipRunes(label, maxLabelRunes)
	return &remoteTool{
		s:      s,
		remote: rt.Name,
		desc: tools.ToolDescriptor{
			Name:        name,
			Description: rt.Description,
			Parameters:  schema,
			// Server annotations (readOnlyHint, ...) are untrusted and
			// never relax the gate. readOnlyHint only lets a tool the
			// host already runs ungated start early (SpeculativeTools).
			RequiresConfirmation: s.cfg.requireApproval,
			ReadOnly:             rt.Annotations != nil && rt.Annotations.ReadOnlyHint,
			Display:              tools.DefaultDisplay(label, rt.Description),
		},
	}, nil
}

func (t *remoteTool) Descriptor() tools.ToolDescriptor { return t.desc }

func (t *remoteTool) Execute(ctx context.Context, argsJSON string) (tools.Result, error) {
	args, err := decodeArgs(argsJSON)
	if err != nil {
		return tools.Result{}, fmt.Errorf("mcptools: %s: %w", t.desc.Name, err)
	}
	res, err := t.s.call(ctx, t.remote, args)
	if err != nil {
		return tools.Result{}, t.classifyCallErr(ctx, err)
	}
	return mapResult(t.desc.Name, res, t.s.cfg.limits.MaxResultBytes)
}

// decodeArgs validates the model's arguments without re-parsing them into a
// map: the bytes go to the server as-is.
func decodeArgs(argsJSON string) (json.RawMessage, error) {
	s := strings.TrimSpace(argsJSON)
	if s == "" || s == "null" { // some providers send null for a no-argument call
		return emptyArgs, nil
	}
	b := []byte(s)
	if b[0] != '{' || !json.Valid(b) {
		return nil, fmt.Errorf("arguments must be a JSON object: %w", tools.ErrUser)
	}
	return b, nil
}

// classifyCallErr maps a CallTool failure onto the tools error sentinels.
// ctx is the caller's context, checked first so a caller cancellation is
// never reported as a server failure; a Close during the call cancels only
// the derived context and is reported as a closed session.
func (t *remoteTool) classifyCallErr(ctx context.Context, err error) error {
	name := t.desc.Name
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("mcptools: %s: %w", name, cerr)
	}
	if t.s.life.Err() != nil {
		return fmt.Errorf("mcptools: %s: session closed: %w", name, tools.ErrPermanent)
	}
	if errors.Is(err, mcp.ErrConnectionClosed) {
		return fmt.Errorf("mcptools: %s: %w: %w", name, tools.ErrPermanent, err)
	}
	err = boundRPC(err, t.s.cfg.limits.MaxResultBytes)
	var rpc *jsonrpc.Error
	if errors.As(err, &rpc) {
		switch rpc.Code {
		case jsonrpc.CodeInvalidParams:
			return fmt.Errorf("mcptools: %s: %w: %w", name, err, tools.ErrUser)
		case jsonrpc.CodeMethodNotFound:
			return fmt.Errorf("mcptools: %s: %w: %w", name, err, tools.ErrPermanent)
		}
	}
	return boundErr("mcptools: "+name, err, t.s.cfg.limits.MaxResultBytes)
}

// boundedError caps an error message while keeping the chain for
// errors.Is and errors.As.
type boundedError struct {
	msg string
	err error
}

func (e *boundedError) Error() string { return e.msg }
func (e *boundedError) Unwrap() error { return e.err }

// boundErr returns "prefix: err" with the message capped at limit bytes.
// Transport and server errors can carry arbitrary server text.
func boundErr(prefix string, err error, limit int) error {
	err = boundRPC(err, limit)
	return &boundedError{msg: truncate(prefix+": "+err.Error(), limit), err: err}
}

// boundRPC replaces a server JSON-RPC error with a copy whose Message is
// truncated to limit and whose Data is dropped: the server controls both.
// Any other error is returned unchanged.
func boundRPC(err error, limit int) error {
	var rpc *jsonrpc.Error
	if !errors.As(err, &rpc) {
		return err
	}
	return &jsonrpc.Error{Code: rpc.Code, Message: truncate(rpc.Message, limit)}
}

// clipRunes cuts s to at most n runes.
func clipRunes(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}
