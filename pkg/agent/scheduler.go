package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// Tool-chaining reference syntax: the LLM can embed <output_of:ID.a.b> (or
// plain <output_of:ID>) inside the ArgsJSON of one tool call to reference the
// output of another tool call in the same turn. The scheduler parses these
// references, topologically orders the calls into execution waves, and
// substitutes each reference with the upstream result before the dependent
// call runs.
//
// The LLM must assign a stable ID to each tool call and use that same ID in
// the <output_of:...> token. Providers (OpenAI, Anthropic, Gemini) surface
// tool_call_id on their response schema, and all models reliably mirror the
// ID they emitted back into any reference token.
//
// Example from the LLM:
//
//	[
//	  {"id": "t1", "name": "fetch_user", "args": {"id": 1}},
//	  {"id": "t2", "name": "fetch_orders", "args": {"user_id": <output_of:t1.id>}}
//	]
//
// After t1 returns {"id": "abc123", "name": "Jane"}, t2 runs with
// {"user_id": "abc123"}.

// refPattern matches <output_of:ID> and <output_of:ID.a.b>. The ID is
// alphanumeric with underscores/hyphens; the path is dot-separated field names
// (same charset).
var refPattern = regexp.MustCompile(`<output_of:([A-Za-z0-9_\-]+)(?:\.([A-Za-z0-9_.\-]+))?>`)

// refAtPattern is refPattern anchored at the start of its input.
var refAtPattern = regexp.MustCompile(`^` + refPattern.String())

// refOpen is the literal every reference starts with.
const refOpen = "<output_of:"

// outputRef is a parsed <output_of:...> reference.
type outputRef struct {
	ID   string // tool-call ID being referenced
	Path string // optional dot-separated JSON path; "" means "full output"
}

// parseRefs scans argsJSON for every <output_of:...> reference and returns
// them in appearance order. The same (ID,Path) pair is returned once per
// occurrence; callers that want uniqueness should dedupe.
func parseRefs(argsJSON string) []outputRef {
	matches := refPattern.FindAllStringSubmatch(argsJSON, -1)
	out := make([]outputRef, 0, len(matches))
	for _, m := range matches {
		out = append(out, outputRef{ID: m[1], Path: m[2]})
	}
	return out
}

// refResolver returns the raw result JSON (or plain string) for a completed
// tool-call ID. ok is false when the ID has not yet produced output.
type refResolver func(id string) (string, bool)

// substituteRefs replaces every <output_of:ID> / <output_of:ID.path> token in
// argsJSON with the resolved upstream value, keeping the JSON well-formed:
//
//   - a bare token (outside any JSON string) becomes the JSON-encoded value;
//   - a token that is a whole JSON string ("<output_of:...>") replaces the
//     string, quotes included, with the JSON-encoded value, so a number
//     stays a number;
//   - a token inside a longer string is replaced by the value's text
//     escaped as string content (a string's characters, or any other
//     value's JSON text).
//
// Numbers keep their exact digits (no float64 round trip) and <, >, & are
// not HTML-escaped. Returns an error if any reference points to an unknown
// ID. A reference whose path does not exist in the output resolves to the
// JSON `null` literal — preserves best-effort chaining instead of aborting
// the wave.
func substituteRefs(argsJSON string, resolve refResolver) (string, error) {
	if !strings.Contains(argsJSON, refOpen) {
		return argsJSON, nil
	}
	r := refSubstituter{src: argsJSON, resolve: resolve}
	return r.run()
}

// refSubstituter carries one substituteRefs pass.
type refSubstituter struct {
	src     string
	resolve refResolver
	sb      strings.Builder
	err     error
}

// run scans src once, tracking whether the cursor is inside a JSON string,
// and rewrites each reference according to where it sits.
func (r *refSubstituter) run() (string, error) {
	src := r.src
	r.sb.Grow(len(src))
	inStr, esc := false, false
	strStart, cursor := -1, 0
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c == '<' && !esc && strings.HasPrefix(src[i:], refOpen) {
			if m := refAtPattern.FindStringSubmatchIndex(src[i:]); m != nil {
				end := i + m[1]
				id, path := src[i+m[2]:i+m[3]], ""
				if m[4] >= 0 {
					path = src[i+m[4] : i+m[5]]
				}
				if inStr && strStart == i-1 && end < len(src) && src[end] == '"' {
					// The token is the whole string: replace it, quotes too.
					r.sb.WriteString(src[cursor:strStart])
					r.writeValue(id, path, src[strStart:end+1], false)
					cursor, inStr = end+1, false
					i = end
					continue
				}
				r.sb.WriteString(src[cursor:i])
				r.writeValue(id, path, src[i:end], inStr)
				cursor = end
				i = end - 1
				continue
			}
		}
		switch {
		case esc:
			esc = false
		case inStr && c == '\\':
			esc = true
		case c == '"':
			if !inStr {
				strStart = i
			}
			inStr = !inStr
		}
	}
	r.sb.WriteString(src[cursor:])
	return r.sb.String(), r.err
}

// writeValue writes the value of reference id.path, as JSON or (inString)
// as JSON string content. On failure it records the first error and keeps
// the original token text.
func (r *refSubstituter) writeValue(id, path, original string, inString bool) {
	raw, ok := r.resolve(id)
	if !ok {
		r.fail(fmt.Errorf("agent: substituteRefs: unknown tool-call reference %q", id), original)
		return
	}
	val := extractPath(raw, path)
	enc, err := marshalJSONNoHTMLEscape(val)
	if err != nil {
		r.fail(fmt.Errorf("agent: substituteRefs: encode %q.%q: %w", id, path, err), original)
		return
	}
	if !inString {
		r.sb.Write(enc)
		return
	}
	if _, isStr := val.(string); !isStr {
		// Embed the value's JSON text as string content.
		if enc, err = marshalJSONNoHTMLEscape(string(enc)); err != nil {
			r.fail(fmt.Errorf("agent: substituteRefs: encode %q.%q: %w", id, path, err), original)
			return
		}
	}
	r.sb.Write(enc[1 : len(enc)-1]) // drop the quotes: string content only
}

func (r *refSubstituter) fail(err error, original string) {
	if r.err == nil {
		r.err = err
	}
	r.sb.WriteString(original)
}

// marshalJSONNoHTMLEscape is json.Marshal without HTML escaping of <, >, &.
func marshalJSONNoHTMLEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// decodeJSONNumber decodes raw as one JSON value, keeping numbers as
// json.Number so large integers survive. ok is false when raw is not
// exactly one valid JSON value.
func decodeJSONNumber(raw string) (v any, ok bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// extractPath returns the JSON-decoded node at path inside raw. If raw is not
// valid JSON, the full string is returned for the empty path and nil for any
// non-empty path. Missing path segments resolve to nil.
func extractPath(raw, path string) any {
	node, ok := decodeJSONNumber(raw)
	if path == "" {
		if ok {
			return node
		}
		// Not JSON — treat as a plain string value.
		return raw
	}
	if !ok {
		return nil
	}
	for seg := range strings.SplitSeq(path, ".") {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		node, ok = m[seg]
		if !ok {
			return nil
		}
	}
	return node
}

// scheduleToolCalls orders calls into execution waves respecting
// <output_of:...> dependencies: every call in wave i can run in parallel, and
// every call in wave i depends only on calls in waves 0..i-1.
//
// Calls with no references form wave 0. Calls that reference an unknown ID
// (not present in this batch) return an error — the caller should surface it
// to the LLM as a retry hint. Cyclic references likewise return an error.
//
// The input slice is not mutated; each wave preserves the caller's original
// tool-call ordering for deterministic behavior.
func scheduleToolCalls(calls []PendingToolCall) ([][]PendingToolCall, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	byID := make(map[string]PendingToolCall, len(calls))
	order := make(map[string]int, len(calls))
	for i, c := range calls {
		if _, dup := byID[c.ID]; dup {
			return nil, fmt.Errorf("agent: scheduleToolCalls: duplicate tool-call ID %q", c.ID)
		}
		byID[c.ID] = c
		order[c.ID] = i
	}

	// Build adjacency + indegree. deps[id] = set of IDs that id depends on.
	deps := make(map[string]map[string]struct{}, len(calls))
	indeg := make(map[string]int, len(calls))
	for _, c := range calls {
		indeg[c.ID] = 0
		deps[c.ID] = make(map[string]struct{})
	}
	for _, c := range calls {
		for _, r := range parseRefs(c.ArgsJSON) {
			if _, exists := byID[r.ID]; !exists {
				return nil, fmt.Errorf("agent: scheduleToolCalls: call %q references unknown ID %q", c.ID, r.ID)
			}
			if r.ID == c.ID {
				return nil, fmt.Errorf("agent: scheduleToolCalls: call %q references itself", c.ID)
			}
			if _, seen := deps[c.ID][r.ID]; seen {
				continue
			}
			deps[c.ID][r.ID] = struct{}{}
			indeg[c.ID]++
		}
	}

	// Kahn's algorithm layered into waves.
	var waves [][]PendingToolCall
	remaining := len(calls)
	for remaining > 0 {
		var ready []string
		for id, n := range indeg {
			if n == 0 {
				ready = append(ready, id)
			}
		}
		if len(ready) == 0 {
			return nil, fmt.Errorf("agent: scheduleToolCalls: cycle detected among tool calls")
		}
		sort.Slice(ready, func(i, j int) bool { return order[ready[i]] < order[ready[j]] })

		wave := make([]PendingToolCall, 0, len(ready))
		for _, id := range ready {
			wave = append(wave, byID[id])
			delete(indeg, id)
			remaining--
		}
		// Decrement indegrees of nodes depending on the ones we just scheduled.
		for depID, depSet := range deps {
			if _, stillPending := indeg[depID]; !stillPending {
				continue
			}
			for _, scheduled := range wave {
				if _, isDep := depSet[scheduled.ID]; isDep {
					indeg[depID]--
				}
			}
		}
		waves = append(waves, wave)
	}
	return waves, nil
}
