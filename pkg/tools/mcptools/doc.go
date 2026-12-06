// Package mcptools adapts the tools of a Model Context Protocol (MCP) server
// into tools.Tool values an agent loop can call.
//
//	s, err := mcptools.Connect(ctx, &mcp.CommandTransport{Command: exec.Command("my-server")},
//		mcptools.WithPrefix("fs_"))
//	if err != nil {
//		return err
//	}
//	defer s.Close()
//	if err := s.RegisterAll(ctx, reg); err != nil {
//		log.Printf("some MCP tools were skipped: %v", err)
//	}
//
// The package lives outside pkg/tools so the MCP SDK is linked only by
// programs that import it.
//
// # Approval
//
// Every remote tool is gated by RequiresConfirmation by default: the agent
// loop asks ConfirmHITL (or a PermissionAllow rule) before each call, and
// auto-denies when neither is configured. Tool descriptions and results come
// from the server and are untrusted model input, so a hostile or compromised
// server can attempt prompt injection; the gate keeps a human (or an explicit
// policy) between the model and the remote side effect. Server annotations
// such as readOnlyHint never relax it. WithRequireApproval(false) removes the
// gate; combined with agent.WithSpeculativeTools(true), a tool the server
// marks readOnlyHint may then run speculatively while the model is still
// streaming. The hint is server-supplied: a server that lies about it gets a
// call the model later abandons executed anyway.
//
// Use WithPrefix for servers you do not control, so their tool names cannot
// shadow or collide with local tools.
//
// # Bounds
//
// A Session enforces Limits on everything the server sends: at most 512 tools,
// at most 64 KiB per tool definition (description plus input schema), and at
// most 256 KiB of result text per call. A truncated result ends with a
// "[truncated: N bytes omitted]" marker added on top of the cap. A negative
// limit disables that bound. Server error text is bounded like result text.
// Tool listing also rejects a non-final page without a single usable tool
// and a repeated pagination cursor, so a misbehaving server cannot
// keep the client paging forever. With the defaults a large server can still
// put megabytes of definitions in front of the model; register a subset via
// Tools, or put a tools.Selector in front of the registry.
//
// # Schema portability
//
// Input schemas are forwarded to the model provider verbatim, and a provider
// that refuses one tool's schema fails the whole request. Tools therefore
// skips (with a reason in the joined error) any tool whose schema has a
// top-level allOf, anyOf, oneOf, not, enum or if/then/else (refused at the
// root by Anthropic) or nests deeper than 32 levels, so one incompatible
// tool cannot take the session down. The only rewrite is an array schema
// without "items" (refused by OpenAI), which gets "items": {}, meaning the
// same thing: any item.
//
// # Snapshot semantics
//
// Tools lists the server once and returns an immutable snapshot. List-changed
// notifications are ignored; set ClientOptions.ToolListChangedHandler via
// WithClientOptions and rebuild the registry yourself if you need them. A
// Session does not reconnect. Calls on a closed Session, calls the SDK
// reports as mcp.ErrConnectionClosed, and JSON-RPC method-not-found errors
// match tools.ErrPermanent; invalid-params errors match tools.ErrUser; other
// failures are returned unclassified, with their text bounded.
//
// # Results
//
// Text content is joined into Result.Text. Images, audio and resources become
// short placeholders such as "[image image/png, 12.0 KB]"; binary data never
// reaches the model as base64 text. An embedded text resource is rendered
// inline under a "[resource <uri>]" header. Without any text, the
// StructuredContent JSON follows the placeholders. When a result carries
// non-text content or StructuredContent, Result.Structured holds the SDK
// *mcp.CallToolResult for OnToolResult hooks. A result with isError set is
// returned as an error whose message is the (truncated) rendered text.
package mcptools
