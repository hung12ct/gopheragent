package mcptools

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestToolName(t *testing.T) {
	tests := []struct {
		prefix, remote, want string
		wantErr              bool
	}{
		{"", "search", "search", false},
		{"", "1st", "_1st", false},
		{"", "-x", "_-x", false},
		{"", "a.b/c", "a_b_c", false},
		{"", ".hidden", "_hidden", false},
		{"", "héllo", "h_llo", false},
		{"", "ünï", "_n_", false},
		{"", strings.Repeat("a", 64), strings.Repeat("a", 64), false},
		{"", strings.Repeat("a", 65), "", true},
		{"p_", strings.Repeat("a", 63), "", true},
		{"", "", "", true},
		{"", "exit_plan_mode", "", true},
		{"exit_", "plan_mode", "", true},
		{"exit.", "plan.mode", "", true},
	}
	for _, tc := range tests {
		got, err := toolName(tc.prefix, tc.remote)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("toolName(%q, %q) = %q, %v; want %q, err=%v", tc.prefix, tc.remote, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestSanitize_ValidNameDoesNotAllocate(t *testing.T) {
	s := "already_valid-Name9"
	if n := testing.AllocsPerRun(100, func() { _ = sanitize(s) }); n != 0 {
		t.Fatalf("sanitize allocated %v times for a valid name", n)
	}
}

func TestNormalizeSchema(t *testing.T) {
	tests := []struct {
		name     string
		in       any
		wantRaw  string
		wantReq  []string
		wantErr  string
		wantProp []string
	}{
		{name: "nil", in: nil, wantRaw: `{"properties":{},"type":"object"}`},
		{name: "missing type", in: map[string]any{"properties": map[string]any{"q": map[string]any{"type": "string"}}},
			wantRaw: `{"properties":{"q":{"type":"string"}},"type":"object"}`, wantProp: []string{"q"}},
		{name: "raw message keeps keywords", in: json.RawMessage(`{"type":"object","$defs":{"d":{}},"additionalProperties":false,"required":["a",1]}`),
			wantRaw: `{"$defs":{"d":{}},"additionalProperties":false,"properties":{},"required":["a"],"type":"object"}`, wantReq: []string{"a"}},
		{name: "bytes", in: []byte(`{"type":"object"}`), wantRaw: `{"properties":{},"type":"object"}`},
		{name: "struct is remarshaled", in: struct {
			Type string `json:"type"`
		}{"object"}, wantRaw: `{"properties":{},"type":"object"}`},
		{name: "non-array required dropped", in: map[string]any{"type": "object", "required": "a"}, wantRaw: `{"properties":{},"type":"object"}`},
		{name: "non-object type", in: map[string]any{"type": "array"}, wantErr: `type must be "object"`},
		{name: "boolean schema", in: true, wantErr: "must be a JSON object"},
		{name: "nested array with items ok", in: map[string]any{"type": "object", "properties": map[string]any{
			"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
			wantRaw: `{"properties":{"tags":{"items":{"type":"string"},"type":"array"}},"type":"object"}`, wantProp: []string{"tags"}},
		{name: "nested anyOf ok", in: map[string]any{"type": "object", "properties": map[string]any{
			"v": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}}}},
			wantRaw: `{"properties":{"v":{"anyOf":[{"type":"string"},{"type":"null"}]}},"type":"object"}`, wantProp: []string{"v"}},
		{name: "top-level anyOf", in: map[string]any{"type": "object", "anyOf": []any{}}, wantErr: `top-level "anyOf"`},
		{name: "top-level if", in: map[string]any{"type": "object", "if": map[string]any{}}, wantErr: `top-level "if"`},
		{name: "array without items gets items", in: map[string]any{"type": "object", "properties": map[string]any{
			"tags": map[string]any{"type": "array"}}},
			wantRaw: `{"properties":{"tags":{"items":{},"type":"array"}},"type":"object"}`, wantProp: []string{"tags"}},
		{name: "array type list without items in $defs gets items", in: map[string]any{"type": "object", "$defs": map[string]any{
			"d": map[string]any{"type": []any{"array", "null"}}}},
			wantRaw: `{"$defs":{"d":{"items":{},"type":["array","null"]}},"properties":{},"type":"object"}`},
		{name: "array without items under anyOf items gets items", in: map[string]any{"type": "object", "properties": map[string]any{
			"x": map[string]any{"type": "array", "items": map[string]any{"anyOf": []any{map[string]any{"type": "array"}}}}}},
			wantRaw: `{"properties":{"x":{"items":{"anyOf":[{"items":{},"type":"array"}]},"type":"array"}},"type":"object"}`, wantProp: []string{"x"}},
		{name: "too deep", in: deepSchema(40), wantErr: "nested deeper than 32"},
		{name: "parameter name with brackets", in: map[string]any{"type": "object", "properties": map[string]any{"uids[]": map[string]any{"type": "array"}}}, wantErr: `parameter name "uids[]"`},
		{name: "nested parameter name with dollar", in: map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "object", "properties": map[string]any{"$.xgafv": map[string]any{"type": "string"}}}}}, wantErr: `parameter name "$.xgafv"`},
		{name: "bad properties", in: map[string]any{"type": "object", "properties": []any{}}, wantErr: "properties must be an object"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeSchema("t", tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), `"t"`) {
					t.Fatalf("err = %v, want it to name the tool and mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeSchema: %v", err)
			}
			if string(got.Raw) != tc.wantRaw {
				t.Fatalf("Raw = %s, want %s", got.Raw, tc.wantRaw)
			}
			if got.Type != "object" || got.Properties == nil || !reflect.DeepEqual(got.Required, tc.wantReq) {
				t.Fatalf("derived view = %+v", got)
			}
			for _, p := range tc.wantProp {
				if _, ok := got.Properties[p]; !ok {
					t.Fatalf("property %q missing from %v", p, got.Properties)
				}
			}
		})
	}
}

// deepSchema nests n object levels under "properties.p".
func deepSchema(n int) map[string]any {
	m := map[string]any{"type": "object"}
	for range n {
		m = map[string]any{"type": "object", "properties": map[string]any{"p": m}}
	}
	return m
}
