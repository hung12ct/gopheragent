package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/history"
)

// wireMessages converts memory and returns the messages as the JSON the API
// would receive, normalized through a decode so comparisons ignore key order.
func wireMessages(t *testing.T, memory []history.Message) []any {
	t.Helper()
	req, err := buildRequest(memory)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	b, err := json.Marshal(req.messages)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out []any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

// wantWire decodes a JSON literal into the shape wireMessages returns.
func wantWire(t *testing.T, s string) []any {
	t.Helper()
	var out []any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("decode want: %v", err)
	}
	return out
}

func assertWire(t *testing.T, memory []history.Message, want string) {
	t.Helper()
	got := wireMessages(t, memory)
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(wantWire(t, want))
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("messages:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestBuildRequest_MergesParallelToolResults(t *testing.T) {
	assertWire(t, []history.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "a", Name: "f", Arguments: `{}`},
			{ID: "b", Name: "f", Arguments: `{}`},
		}},
		{Role: "tool", ToolCallID: "a", Content: "ra"},
		{Role: "tool", ToolCallID: "b", Content: "rb"},
		{Role: "user", Content: "next"},
	}, `[
		{"role":"user","content":[{"type":"text","text":"q"}]},
		{"role":"assistant","content":[
			{"type":"tool_use","id":"a","name":"f","input":{}},
			{"type":"tool_use","id":"b","name":"f","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"a","is_error":false,"content":[{"type":"text","text":"ra"}]},
			{"type":"tool_result","tool_use_id":"b","is_error":false,"content":[{"type":"text","text":"rb"}]},
			{"type":"text","text":"next"}]}
	]`)
}

func TestBuildRequest_MergesConsecutiveAssistantTurns(t *testing.T) {
	assertWire(t, []history.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", Content: "one"},
		{Role: "assistant", Content: "two"},
	}, `[
		{"role":"user","content":[{"type":"text","text":"q"}]},
		{"role":"assistant","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}
	]`)
}

// A tool result joining a user message that already carries text goes in
// ahead of the text: the API wants tool_result blocks first.
func TestBuildRequest_ToolResultPrecedesTextInMergedTurn(t *testing.T) {
	assertWire(t, []history.Message{
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "a", Name: "f", Arguments: `{}`}}},
		{Role: "user", Content: "note"},
		{Role: "tool", ToolCallID: "a", Content: "ra"},
	}, `[
		{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"a","is_error":false,"content":[{"type":"text","text":"ra"}]},
			{"type":"text","text":"note"}]}
	]`)
}

// The API rejects empty or whitespace-only text blocks and messages without
// blocks, so one empty turn in history must not wedge the session.
func TestBuildRequest_DropsEmptyText(t *testing.T) {
	assertWire(t, []history.Message{
		{Role: "system", Content: "  "},
		{Role: "user", Content: "q"},
		{Role: "assistant", Content: ""},
		{Role: "user", Content: " \n"},
		{Role: "assistant", Content: "\t", ToolCalls: []history.ToolCall{{ID: "a", Name: "f", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "a", Content: ""},
	}, `[
		{"role":"user","content":[{"type":"text","text":"q"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","is_error":false}]}
	]`)
	req, err := buildRequest([]history.Message{{Role: "system", Content: " "}})
	if err != nil || len(req.system) != 0 {
		t.Fatalf("blank system message must be dropped: %+v, %v", req.system, err)
	}
}

func TestBuildRequest_EmptyToolArgsBecomeEmptyObject(t *testing.T) {
	assertWire(t, []history.Message{
		{Role: "assistant", ToolCalls: []history.ToolCall{
			{ID: "a", Name: "f", Arguments: ""},
			{ID: "b", Name: "f", Arguments: " "},
			{ID: "c", Name: "f", Arguments: "null"},
		}},
	}, `[
		{"role":"assistant","content":[
			{"type":"tool_use","id":"a","name":"f","input":{}},
			{"type":"tool_use","id":"b","name":"f","input":{}},
			{"type":"tool_use","id":"c","name":"f","input":{}}]}
	]`)
	if _, err := buildRequest([]history.Message{{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "a", Name: "f", Arguments: "[1]"}}}}); err == nil {
		t.Fatal("non-object arguments must still be rejected")
	}
}

// A system message after the conversation started is sent in place as user
// text, after the round's tool results, instead of being hoisted into the
// system prompt (which would also bust the prompt cache).
func TestBuildRequest_LateSystemMessageStaysInPlace(t *testing.T) {
	memory := []history.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "a", Name: "f", Arguments: `{}`}}},
		{Role: "tool", ToolCallID: "a", Content: "ra"},
		{Role: "system", Content: "wrap up"},
	}
	assertWire(t, memory, `[
		{"role":"user","content":[{"type":"text","text":"q"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"a","is_error":false,"content":[{"type":"text","text":"ra"}]},
			{"type":"text","text":"<system>\nwrap up\n</system>"}]}
	]`)
	req, err := buildRequest(memory)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	if len(req.system) != 1 || req.system[0].Text != "sys" {
		t.Fatalf("system prompt must hold only the leading system message, got %+v", req.system)
	}
}

// The API rejects more than four cache_control blocks. System breakpoints
// are kept, then the newest message ones.
func TestBuildRequest_CapsCacheBreakpoints(t *testing.T) {
	memory := []history.Message{{Role: "system", Content: "sys", CacheHint: true}}
	for _, c := range []string{"u1", "a1", "u2", "a2", "u3", "a3"} {
		role := "user"
		if c[0] == 'a' {
			role = "assistant"
		}
		memory = append(memory, history.Message{Role: role, Content: c, CacheHint: true})
	}
	req, err := buildRequest(memory)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	if req.system[0].CacheControl.Type == "" {
		t.Fatal("system breakpoint must be kept")
	}
	var kept []string
	for _, m := range req.messages {
		for _, blk := range m.Content {
			if blk.OfText.CacheControl.Type != "" {
				kept = append(kept, blk.OfText.Text)
			}
		}
	}
	if got := strings.Join(kept, ","); got != "a2,u3,a3" {
		t.Fatalf("kept message breakpoints = %q, want the newest three", got)
	}
}
