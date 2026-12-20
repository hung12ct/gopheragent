package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/toolsfake"
	"google.golang.org/genai"
)

const rawToolSchema = `{"type":"object","$defs":{"unit":{"type":"string","enum":["c","f"]}},"properties":{"city":{"type":"string"},"unit":{"$ref":"#/$defs/unit"},"days":{"anyOf":[{"type":"integer"},{"type":"null"}]}},"required":["city"],"additionalProperties":false}`

// requestDeclarations sends one request carrying a tool per schema and
// returns each decoded function declaration from the wire, by name.
func requestDeclarations(t *testing.T, schemas map[string]tools.ToolSchema) map[string]map[string]any {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\r\n\r\n")
	}))
	t.Cleanup(srv.Close)
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	p := &Provider{client: client, model: "gemini-test"}

	reg := tools.NewRegistry()
	for name, s := range schemas {
		reg.Register(toolsfake.NewTool(name).WithSchema(s))
	}
	if _, err := p.GenerateStream(context.Background(), []history.Message{{Role: "user", Content: "hi"}}, reg, make(chan agent.StreamEvent, 16)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req struct {
		Tools []struct {
			FunctionDeclarations []map[string]any `json:"functionDeclarations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if len(req.Tools) != 1 || len(req.Tools[0].FunctionDeclarations) != len(schemas) {
		t.Fatalf("tools = %s, want %d declarations", body, len(schemas))
	}
	out := make(map[string]map[string]any, len(schemas))
	for _, fd := range req.Tools[0].FunctionDeclarations {
		name, _ := fd["name"].(string)
		out[name] = fd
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
)

func TestGenerateStream_RawToolSchemaSentVerbatim(t *testing.T) {
	assertRawDeclaration(t, requestDeclarations(t, map[string]tools.ToolSchema{"weather": rawSchema})["weather"])
}

func TestGenerateStream_ToolSchemaWithoutRaw(t *testing.T) {
	assertPlainDeclaration(t, requestDeclarations(t, map[string]tools.ToolSchema{"weather": plainSchema})["weather"])
}

func TestGenerateStream_MixedRawAndPlainToolSchemas(t *testing.T) {
	fds := requestDeclarations(t, map[string]tools.ToolSchema{"raw": rawSchema, "plain": plainSchema})
	assertRawDeclaration(t, fds["raw"])
	assertPlainDeclaration(t, fds["plain"])
}

func assertRawDeclaration(t *testing.T, fd map[string]any) {
	t.Helper()
	var want any
	if err := json.Unmarshal([]byte(rawToolSchema), &want); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	if !reflect.DeepEqual(fd["parametersJsonSchema"], want) {
		t.Fatalf("parametersJsonSchema = %#v, want %#v", fd["parametersJsonSchema"], want)
	}
	if _, ok := fd["parameters"]; ok {
		t.Fatalf("parameters must be absent when Raw is set, got %#v", fd["parameters"])
	}
}

func assertPlainDeclaration(t *testing.T, fd map[string]any) {
	t.Helper()
	if _, ok := fd["parameters"]; ok {
		t.Fatalf("parameters must be absent, got %#v", fd["parameters"])
	}
	want := map[string]any{
		"type":       "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}},
		"required":   []any{"city"},
	}
	if !reflect.DeepEqual(fd["parametersJsonSchema"], want) {
		t.Fatalf("parametersJsonSchema = %#v, want %#v", fd["parametersJsonSchema"], want)
	}
}

// Properties with no plain type (free-form values, unions) used to be
// dropped along with their required entry.
func TestGenerateStream_UntypedPropertiesReachTheModel(t *testing.T) {
	schema := tools.ToolSchema{
		Type: "object",
		Properties: map[string]any{
			"value": map[string]any{"description": "any JSON value"},
			"id":    map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}}},
		},
		Required: []string{"value", "id"},
	}
	fd := requestDeclarations(t, map[string]tools.ToolSchema{"set": schema})["set"]
	js, _ := fd["parametersJsonSchema"].(map[string]any)
	props, _ := js["properties"].(map[string]any)
	if _, ok := props["value"]; !ok {
		t.Fatalf("untyped property dropped: %#v", js)
	}
	if _, ok := props["id"]; !ok {
		t.Fatalf("anyOf property dropped: %#v", js)
	}
	if !reflect.DeepEqual(js["required"], []any{"value", "id"}) {
		t.Fatalf("required = %#v, want both names", js["required"])
	}
}
