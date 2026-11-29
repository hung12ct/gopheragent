// Command mcp_client connects an in-process MCP server to a tool registry
// with pkg/tools/mcptools. It runs offline; with OPENAI_API_KEY set it also
// lets an agent call the remote tool behind a HITL approval.
//
//	go run ./examples/mcp_client
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/llm/openai"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/mcptools"
)

type addArgs struct {
	A int `json:"a" jsonschema:"first addend"`
	B int `json:"b" jsonschema:"second addend"`
}

type addOut struct {
	Sum int `json:"sum"`
}

// startServer runs a one-tool MCP server and returns the client end of an
// in-memory transport. A real server would be reached with
// mcp.CommandTransport (stdio) or mcp.StreamableClientTransport (HTTP).
func startServer(ctx context.Context) (mcp.Transport, error) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "calc", Version: "v1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add", Description: "Add two integers."},
		func(_ context.Context, _ *mcp.CallToolRequest, in addArgs) (*mcp.CallToolResult, addOut, error) {
			return nil, addOut{Sum: in.A + in.B}, nil
		})
	clientT, serverT := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		return nil, err
	}
	return clientT, nil
}

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) (err error) {
	t, err := startServer(ctx)
	if err != nil {
		return fmt.Errorf("start server: %w", err)
	}
	s, err := mcptools.Connect(ctx, t, mcptools.WithPrefix("calc_"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	reg := tools.NewRegistry()
	if err := s.RegisterAll(ctx, reg); err != nil {
		return err
	}
	for _, tool := range reg.All() {
		d := tool.Descriptor()
		fmt.Printf("tool %s (confirm=%v): %s\n  schema: %s\n", d.Name, d.RequiresConfirmation, d.Description, d.Parameters.Raw)
	}

	tool, ok := reg.Get("calc_add")
	if !ok {
		return errors.New("calc_add not registered")
	}
	res, err := tool.Execute(ctx, `{"a": 2, "b": 40}`)
	if err != nil {
		return err
	}
	fmt.Println("direct call:", res.Text)

	if os.Getenv("OPENAI_API_KEY") == "" {
		return nil
	}
	return runAgent(ctx, reg)
}

// runAgent lets a model call calc_add. Remote tools require confirmation by
// default, so the loop asks ConfirmHITL first; this one logs and approves.
func runAgent(ctx context.Context, reg *tools.Registry) error {
	provider, err := openai.New("", "gpt-4o-mini")
	if err != nil {
		return err
	}
	approve := func(_ context.Context, name, args string) bool {
		fmt.Printf("approve %s %s? yes\n", name, args)
		return true
	}
	loop := agent.New(history.NewInMemSessionManager("Use the calculator tools."), reg, provider,
		agent.WithHITL(approve, 0))
	answer, err := loop.RunIteration(ctx, "demo", "What is 1234 + 4321?")
	if err != nil {
		return err
	}
	fmt.Println("agent:", answer)
	return nil
}
