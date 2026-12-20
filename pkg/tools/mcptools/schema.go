package mcptools

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/tools"
)

const (
	// maxToolName is the tightest tool-name limit among the supported
	// providers.
	maxToolName = 64
	// reservedExitPlanMode mirrors agent.ExitPlanModeToolName; pkg/agent is
	// not imported so this package depends on pkg/tools only.
	reservedExitPlanMode = "exit_plan_mode"
)

// toolName returns the model-facing name for a remote tool.
func toolName(prefix, remote string) (string, error) {
	if remote == "" {
		return "", errors.New("mcptools: server listed a tool with an empty name")
	}
	name := sanitize(prefix + remote)
	if len(name) > maxToolName {
		return "", fmt.Errorf("mcptools: tool %.64q: name exceeds %d characters", remote, maxToolName)
	}
	if name == reservedExitPlanMode {
		return "", fmt.Errorf("mcptools: tool %q: name %q is reserved", remote, name)
	}
	return name, nil
}

// sanitize maps s onto the provider-safe alphabet [a-zA-Z0-9_-]: every other
// rune becomes one '_', and a '_' is prepended when the result does not start
// with a letter or '_'. Valid names are returned without allocating.
func sanitize(s string) string {
	if isValidName(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 1)
	if s != "" && needsLead(s[0]) {
		b.WriteByte('_')
	}
	for _, r := range s {
		if r < 0x80 && isNameByte(byte(r)) {
			b.WriteByte(byte(r))
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func isValidName(s string) bool {
	if s == "" || needsLead(s[0]) {
		return false
	}
	for i := range len(s) {
		if !isNameByte(s[i]) {
			return false
		}
	}
	return true
}

// needsLead reports whether a name starting with c needs a leading '_':
// names must start with a letter or '_', and every other invalid byte is
// rewritten to '_' anyway.
func needsLead(c byte) bool {
	return c == '-' || ('0' <= c && c <= '9')
}

func isNameByte(c byte) bool {
	return c == '_' || c == '-' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
}

// normalizeSchema turns a server input schema into a ToolSchema whose Raw is
// the authoritative object and whose fields are the derived view. Raw is
// encoded once here; encoding/json sorts map keys, so the bytes are stable
// across runs and provider prompt caches keep hitting.
func normalizeSchema(remote string, in any) (tools.ToolSchema, error) {
	m, err := schemaMap(in)
	if err != nil {
		return tools.ToolSchema{}, fmt.Errorf("mcptools: tool %q: input schema: %w", remote, err)
	}
	if typ, ok := m["type"]; !ok {
		m["type"] = "object"
	} else if typ != "object" {
		return tools.ToolSchema{}, fmt.Errorf("mcptools: tool %q: input schema type must be \"object\"", remote)
	}
	var props map[string]any
	switch p := m["properties"].(type) {
	case nil:
		props = map[string]any{}
		m["properties"] = props
	case map[string]any:
		props = p
	default:
		return tools.ToolSchema{}, fmt.Errorf("mcptools: tool %q: input schema properties must be an object", remote)
	}
	if err := checkPortable(m); err != nil {
		return tools.ToolSchema{}, fmt.Errorf("mcptools: tool %q: input schema: %w", remote, err)
	}
	required := requiredNames(m)
	raw, err := json.Marshal(m)
	if err != nil {
		return tools.ToolSchema{}, fmt.Errorf("mcptools: tool %q: encode input schema: %w", remote, err)
	}
	return tools.ToolSchema{Type: "object", Properties: props, Required: required, Raw: raw}, nil
}

// maxSchemaDepth bounds the portability walk over nested schemas.
const maxSchemaDepth = 32

// topLevelRejected lists root keywords at least one provider refuses on a
// tool's input schema (Anthropic rejects root composition keywords).
var topLevelRejected = [...]string{"allOf", "anyOf", "oneOf", "not", "enum", "if", "then", "else"}

// checkPortable rejects schema shapes a supported provider refuses. Raw is
// sent verbatim and one refused tool fails the whole request, so such a tool
// is skipped; the one meaning-preserving fix (see checkNode) is applied in
// place before Raw is encoded.
func checkPortable(m map[string]any) error {
	for _, k := range topLevelRejected {
		if _, ok := m[k]; ok {
			return fmt.Errorf("top-level %q is not accepted by every provider", k)
		}
	}
	return checkNode(m, 0)
}

// checkNode walks the subschema keywords of node, bounded by depth, and
// gives an array schema without "items" (OpenAI refuses it) "items": {},
// which accepts any item as before. Nested maps are shared with the derived
// Properties view, so it stays consistent.
func checkNode(node any, depth int) error {
	m, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	if depth > maxSchemaDepth {
		return fmt.Errorf("nested deeper than %d levels", maxSchemaDepth)
	}
	if _, has := m["items"]; !has && isArrayType(m["type"]) {
		m["items"] = map[string]any{}
	}
	for k, v := range m {
		var err error
		switch k {
		case "properties", "patternProperties", "$defs", "definitions":
			if sub, ok := v.(map[string]any); ok {
				for name, s := range sub {
					if k == "properties" && !portablePropertyName(name) {
						err = fmt.Errorf("parameter name %.64q is not accepted by every provider", name)
						break
					}
					if err = checkNode(s, depth+1); err != nil {
						err = fmt.Errorf("%.64s: %w", name, err)
						break
					}
				}
			}
		case "items", "additionalProperties", "not", "contains":
			err = checkNode(v, depth+1)
		case "allOf", "anyOf", "oneOf", "prefixItems":
			if list, ok := v.([]any); ok {
				for _, s := range list {
					if err = checkNode(s, depth+1); err != nil {
						break
					}
				}
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

// portablePropertyName reports whether name matches ^[a-zA-Z0-9_.-]{1,64}$,
// the property-key pattern Anthropic enforces: one key outside it (MCP
// servers list keys such as "uids[]" or "$.xgafv") fails the whole request
// with a 400. Nested keys are checked too, as whether Anthropic does is
// unconfirmed and the check costs nothing.
func portablePropertyName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '_', c == '.', c == '-':
		default:
			return false
		}
	}
	return true
}

func isArrayType(t any) bool {
	switch t := t.(type) {
	case string:
		return t == "array"
	case []any:
		for _, e := range t {
			if e == "array" {
				return true
			}
		}
	}
	return false
}

// requiredNames keeps the string entries of m["required"] and writes them
// back, so Raw and the derived view agree.
func requiredNames(m map[string]any) []string {
	v, ok := m["required"]
	if !ok {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		delete(m, "required")
		return nil
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	m["required"] = out
	return out
}

// schemaMap returns the schema as a JSON object. The SDK client already
// decodes schemas into map[string]any; that map is owned by the listing
// result and is used in place.
func schemaMap(in any) (map[string]any, error) {
	switch v := in.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		if v == nil {
			return map[string]any{}, nil
		}
		return v, nil
	case json.RawMessage:
		return decodeObject(v)
	case []byte:
		return decodeObject(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return decodeObject(b)
	}
}

func decodeObject(b []byte) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, errors.New("must be a JSON object")
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}
