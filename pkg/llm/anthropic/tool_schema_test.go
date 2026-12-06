package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/toolsfake"
)

const rawToolSchema = `{"type":"object","$defs":{"unit":{"type":"string","enum":["c","f"]}},"properties":{"city":{"type":"string"},"unit":{"$ref":"#/$defs/unit"},"days":{"anyOf":[{"type":"integer"},{"type":"null"}]}},"required":["city"],"additionalProperties":false}`

func decodeJSON(t *testing.T, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return v
}

// Pins the SDK behavior inputSchema relies on: an Override'd
// ToolInputSchemaParam marshals to exactly the raw bytes, with no
// properties/required/type fields merged in.
func TestInputSchema_RawMarshalsVerbatim(t *testing.T) {
	tp := anthropic.ToolParam{
		Name: "weather",
		InputSchema: inputSchema(tools.ToolSchema{
			Type:       "object",
			Properties: map[string]any{"city": map[string]any{"type": "string"}},
			Raw:        json.RawMessage(rawToolSchema),
		}),
	}
	b, err := json.Marshal(tp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got struct {
		InputSchema json.RawMessage `json:"input_schema"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(decodeJSON(t, got.InputSchema), decodeJSON(t, []byte(rawToolSchema))) {
		t.Fatalf("input_schema = %s, want %s", got.InputSchema, rawToolSchema)
	}
}

// requestInputSchemas sends one request carrying a tool per schema and
// returns each tool's decoded input_schema object from the wire, by name.
func requestInputSchemas(t *testing.T, schemas map[string]tools.ToolSchema) map[string]any {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range textStream("ok", "end_turn") {
			fmt.Fprint(w, f)
		}
	}))
	t.Cleanup(srv.Close)
	client := anthropic.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(srv.URL+"/"))
	p := &Provider{client: &client, model: anthropic.Model("claude-test"), MaxTokens: 1024}

	reg := tools.NewRegistry()
	for name, s := range schemas {
		reg.Register(toolsfake.NewTool(name).WithSchema(s))
	}
	ch := make(chan agent.StreamEvent, 64)
	if _, err := p.GenerateStream(context.Background(), []history.Message{{Role: "user", Content: "hi"}}, reg, ch); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if len(req.Tools) != len(schemas) {
		t.Fatalf("tools = %d, want %d", len(req.Tools), len(schemas))
	}
	out := make(map[string]any, len(req.Tools))
	for _, tl := range req.Tools {
		out[tl.Name] = decodeJSON(t, tl.InputSchema)
	}
	return out
}

var (
	rawSchema = tools.ToolSchema{
		Type:       "object",
		Properties: map[string]any{"city": map[string]any{"type": "string"}},
		Raw:        json.RawMessage(rawToolSchema),
	}
	plainSchema = tools.ToolSchema{
		Type:       "object",
		Properties: map[string]any{"city": map[string]any{"type": "string"}},
		Required:   []string{"city"},
	}
	plainWire = map[string]any{
		"type":       "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}},
		"required":   []any{"city"},
	}
)

func TestGenerateStream_RawToolSchemaSentVerbatim(t *testing.T) {
	got := requestInputSchemas(t, map[string]tools.ToolSchema{"weather": rawSchema})["weather"]
	if want := decodeJSON(t, []byte(rawToolSchema)); !reflect.DeepEqual(got, want) {
		t.Fatalf("input_schema = %#v, want %#v", got, want)
	}
}

func TestGenerateStream_ToolSchemaWithoutRaw(t *testing.T) {
	got := requestInputSchemas(t, map[string]tools.ToolSchema{"weather": plainSchema})["weather"]
	if !reflect.DeepEqual(got, plainWire) {
		t.Fatalf("input_schema = %#v, want %#v", got, plainWire)
	}
}

func TestGenerateStream_MixedRawAndPlainToolSchemas(t *testing.T) {
	got := requestInputSchemas(t, map[string]tools.ToolSchema{"raw": rawSchema, "plain": plainSchema})
	if want := decodeJSON(t, []byte(rawToolSchema)); !reflect.DeepEqual(got["raw"], want) {
		t.Fatalf("raw input_schema = %#v, want %#v", got["raw"], want)
	}
	if !reflect.DeepEqual(got["plain"], plainWire) {
		t.Fatalf("plain input_schema = %#v, want %#v", got["plain"], plainWire)
	}
}

// A tool without parameters has nil Properties; "properties": null is not a
// valid JSON Schema value, and the input_schema key itself is required.
func TestGenerateStream_ToolSchemaWithoutPropertiesSendsEmptyObject(t *testing.T) {
	got := requestInputSchemas(t, map[string]tools.ToolSchema{"ping": {Type: "object"}})["ping"]
	want := map[string]any{"type": "object", "properties": map[string]any{}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("input_schema = %#v, want %#v", got, want)
	}
}
