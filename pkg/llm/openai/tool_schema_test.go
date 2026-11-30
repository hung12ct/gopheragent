package openai

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/toolsfake"
)

const rawToolSchema = `{"type":"object","$defs":{"unit":{"type":"string","enum":["c","f"]}},"properties":{"city":{"type":"string"},"unit":{"$ref":"#/$defs/unit"},"days":{"anyOf":[{"type":"integer"},{"type":"null"}]}},"required":["city"],"additionalProperties":false}`

// toolParameters sends one request carrying a tool per schema and returns
// each tool's decoded function.parameters object from the wire, by name.
func toolParameters(t *testing.T, schemas map[string]tools.ToolSchema) map[string]any {
	t.Helper()
	reg := tools.NewRegistry()
	for name, s := range schemas {
		reg.Register(toolsfake.NewTool(name).WithSchema(s))
	}
	req := captureOpenAIRequest(t, func(p *Provider) {
		ch := make(chan agent.StreamEvent, 16)
		_, _ = p.GenerateStream(context.Background(), []history.Message{{Role: "user", Content: "hi"}}, reg, ch)
	})
	ts, ok := req["tools"].([]any)
	if !ok || len(ts) != len(schemas) {
		t.Fatalf("tools = %#v, want %d entries", req["tools"], len(schemas))
	}
	out := make(map[string]any, len(ts))
	for _, entry := range ts {
		fn, _ := entry.(map[string]any)["function"].(map[string]any)
		name, _ := fn["name"].(string)
		out[name] = fn["parameters"]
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
	}
	plainWire = map[string]any{
		"type":       "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}},
		"required":   []any{},
	}
)

func rawWire(t *testing.T) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(rawToolSchema), &v); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	return v
}

func TestGenerateStream_RawToolSchemaSentVerbatim(t *testing.T) {
	got := toolParameters(t, map[string]tools.ToolSchema{"weather": rawSchema})["weather"]
	if want := rawWire(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("parameters = %#v, want %#v", got, want)
	}
}

func TestGenerateStream_ToolSchemaWithoutRaw(t *testing.T) {
	got := toolParameters(t, map[string]tools.ToolSchema{"weather": plainSchema})["weather"]
	if !reflect.DeepEqual(got, plainWire) {
		t.Fatalf("parameters = %#v, want %#v", got, plainWire)
	}
}

func TestGenerateStream_MixedRawAndPlainToolSchemas(t *testing.T) {
	got := toolParameters(t, map[string]tools.ToolSchema{"raw": rawSchema, "plain": plainSchema})
	if want := rawWire(t); !reflect.DeepEqual(got["raw"], want) {
		t.Fatalf("raw parameters = %#v, want %#v", got["raw"], want)
	}
	if !reflect.DeepEqual(got["plain"], plainWire) {
		t.Fatalf("plain parameters = %#v, want %#v", got["plain"], plainWire)
	}
}
