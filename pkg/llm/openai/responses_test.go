package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/hung12ct/gopheragent/pkg/tools/toolsfake"
)

const (
	reasoningItem = `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"ENC"}`
	completed     = `{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":4,"cache_write_tokens":2}}}}`
)

func sse(events ...string) string {
	return "event: x\ndata: " + strings.Join(events, "\n\nevent: x\ndata: ") + "\n\n"
}

// textItem is the events of one output message.
func textItem(index int, id, phase, text string) []string {
	return []string{
		fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"type":"message","id":%q,"phase":%q}}`, index, id, phase),
		fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"delta":%q}`, index, text),
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"message","id":%q,"phase":%q,"content":[{"type":"output_text","text":%q}]}}`, index, id, phase, text),
	}
}

func itemEvent(kind string, index int, item string) string {
	return fmt.Sprintf(`{"type":"response.output_item.%s","output_index":%d,"item":%s}`, kind, index, item)
}

// responsesServer answers the nth request with the nth body and records what
// it was sent.
type responsesServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	reqs   []map[string]any
	header http.Header
}

func newResponsesServer(t *testing.T, bodies ...string) *responsesServer {
	t.Helper()
	s := &responsesServer{bodies: bodies}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/responses" {
			t.Errorf("request to %s: %v", r.URL.Path, err)
		}
		s.reqs, s.header = append(s.reqs, req), r.Header
		if len(s.reqs) <= len(s.bodies) {
			_, _ = io.WriteString(w, s.bodies[len(s.reqs)-1])
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *responsesServer) provider(t *testing.T, opts ...Option) *Provider {
	t.Helper()
	p, err := New("key", "gpt-6-astra", append([]Option{WithBaseURL(s.URL + "/v1"), WithAPI(APIResponses)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func generate(t *testing.T, p *Provider, ctx context.Context, reg *tools.Registry, msgs ...history.Message) (agent.LLMResult, []agent.StreamEvent, error) {
	t.Helper()
	if msgs == nil {
		msgs = []history.Message{{Role: "user", Content: "hi"}}
	}
	ch := make(chan agent.StreamEvent, 64)
	res, err := p.GenerateStream(ctx, msgs, reg, ch)
	close(ch)
	var events []agent.StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}
	return res, events, err
}

func wantJSON(t *testing.T, got any, want string) {
	t.Helper()
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, w) {
		g, _ := json.Marshal(got)
		t.Fatalf("got  %s\nwant %s", g, want)
	}
}

func TestAPIAuto_PicksByEndpointAndModel(t *testing.T) {
	for _, tt := range []struct {
		model string
		opts  []Option
		want  bool
	}{
		{"gpt-4o", nil, false},
		{"gpt-5.4-mini", nil, false},
		{"o3-mini", nil, false},
		{"ft:gpt-4o:org", nil, false},
		{"ft:gpt-4.1:acme:sales-prod:x", nil, false},
		{"gpt-5-pro", nil, true},
		{"gpt-5.1-codex", nil, true},
		{"gpt-6.1-sol", nil, true},
		{"gpt-7", nil, true},
		{"gpt-6-luna", []Option{WithSeed(1)}, false},
		{"gpt-6-luna", []Option{WithAPI(APIChatCompletions)}, false},
		{"gpt-4o", []Option{WithAPI(APIResponses)}, true},
		{"gpt-6-luna", []Option{WithBaseURL("https://gateway.example/v1")}, false},
		{"gpt-6-luna", []Option{WithBaseURL("https://eu.api.openai.com/v1/")}, true},
	} {
		p, err := New("key", tt.model, tt.opts...)
		if err != nil {
			t.Fatalf("%s: %v", tt.model, err)
		}
		if got := p.responses != nil; got != tt.want {
			t.Errorf("%s with %d options: Responses = %v, want %v", tt.model, len(tt.opts), got, tt.want)
		}
	}
	if _, err := New("key", "gpt-6-luna", WithSeed(1), WithAPI(APIResponses)); err == nil {
		t.Error("a seed the API cannot take was accepted")
	}
	if _, err := New("key", "gpt-5-pro", WithSeed(1)); err == nil {
		t.Error("a seed was accepted for a model only the Responses API serves")
	}
}

func TestResponsesEffort(t *testing.T) {
	ctx := agent.WithThinkingBudget(context.Background(), 1024)
	for _, tt := range []struct {
		model, set, want string
	}{
		{"gpt-6-luna", "", "low"},
		{"ft:gpt-6-luna:acme-prod:support-chat:x", "", "low"},
		{"o3", "", "low"},
		{"o3-pro", "", ""},
		{"gpt-5-pro", "", ""},
		{"gpt-5-pro", "high", "high"},
		{"gpt-5-chat-latest", "", ""},
		{"gpt-4o", "", ""},
	} {
		p, err := New("key", tt.model, WithAPI(APIResponses), WithReasoningEffort(tt.set))
		if err != nil {
			t.Fatal(err)
		}
		if got := p.responsesEffort(ctx); got != tt.want {
			t.Errorf("%s set to %q: effort = %q, want %q", tt.model, tt.set, got, tt.want)
		}
	}
}

func TestResponses_JSONObjectAndSampling(t *testing.T) {
	s := newResponsesServer(t, sse(completed))
	p := s.provider(t, WithJSONMode(JSONModeObject), WithTemperature(0.5), WithTopP(0.25))
	ctx := agent.WithStructuredOutput(context.Background(), agent.StructuredOutput{Schema: map[string]any{"type": "object"}})
	if _, _, err := generate(t, p, ctx, nil); err != nil {
		t.Fatal(err)
	}
	req := s.reqs[0]
	wantJSON(t, req["text"], `{"format":{"type":"json_object"}}`)
	if req["temperature"] != 0.5 || req["top_p"] != 0.25 {
		t.Fatalf("sampling = %v, %v", req["temperature"], req["top_p"])
	}
	if input := req["input"].([]any); len(input) != 2 || !strings.Contains(fmt.Sprint(input[1]), "object") {
		t.Fatalf("input = %v, want the schema instruction last", input)
	}
}

// Errors that every attempt would meet again must not be retried.
func TestResponses_TerminalFailuresAreNotRetried(t *testing.T) {
	for code, want := range map[string]error{
		"bio_policy":                     agent.ErrLLMContentBlocked,
		"image_content_policy_violation": agent.ErrLLMContentBlocked,
		"invalid_prompt":                 agent.ErrLLMContentBlocked,
		"context_length_exceeded":        agent.ErrLLMContextWindow,
	} {
		s := newResponsesServer(t, sse(`{"type":"response.failed","response":{"error":{"code":"`+code+`","message":"m"}}}`))
		al := agent.NewAgentLoop(history.NewInMemSessionManager("sys"), tools.NewRegistry(), s.provider(t))
		al.Retry = &agent.RetryConfig{MaxRetries: 2, BaseDelay: time.Millisecond}
		_, err := al.RunIteration(context.Background(), "s", "go")
		if !errors.Is(err, want) || len(s.reqs) != 1 {
			t.Errorf("%s: %d requests, err = %v, want one and %v", code, len(s.reqs), err, want)
		}
	}
}

func TestResponses_Request(t *testing.T) {
	s := newResponsesServer(t, sse(completed))
	p := s.provider(t, WithReasoningSummary("auto"))
	reg := tools.NewRegistry()
	reg.Register(toolsfake.NewTool("now").WithSchema(tools.ToolSchema{Type: "object"}))
	ctx := agent.WithThinkingBudget(context.Background(), 4096)
	ctx = agent.WithNoToolCalls(ctx)
	ctx = agent.WithStructuredOutput(ctx, agent.StructuredOutput{Name: "r", Schema: map[string]any{"type": "object"}})
	_, _, err := generate(t, p, ctx, reg,
		history.Message{Role: "system", Content: "sys"},
		history.Message{Role: "user", Content: "see", Parts: []history.MediaPart{history.NewImagePartURL("image/png", "https://x/a.png")}},
		history.Message{Role: "assistant", ToolCalls: []history.ToolCall{{ID: "c1", Name: "now", Arguments: "{}"}}},
		history.Message{Role: "tool", ToolCallID: "c1", Content: "noon"},
		history.Message{Role: "assistant", Content: "it is noon"},
	)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON(t, s.reqs[0], `{
		"model":"gpt-6-astra","stream":true,"store":false,"tool_choice":"none",
		"reasoning":{"effort":"medium","summary":"auto"},
		"text":{"format":{"type":"json_schema","name":"r","schema":{"type":"object"},"strict":false}},
		"tools":[{"type":"function","name":"now","description":"`+reg.All()[0].Descriptor().Description+`","strict":false,
			"parameters":{"type":"object","properties":{},"required":[]}}],
		"input":[
			{"role":"system","content":"sys"},
			{"role":"user","content":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"https://x/a.png"}]},
			{"type":"function_call","call_id":"c1","name":"now","arguments":"{}"},
			{"type":"function_call_output","call_id":"c1","output":"noon"},
			{"role":"assistant","content":"it is noon"}]}`)
	if got := s.header.Get("Authorization"); got != "Bearer key" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestResponses_StreamsTextThoughtsAndUsage(t *testing.T) {
	events := []string{
		`{"type":"response.created","response":{"id":"r"}}`,
		itemEvent("added", 0, `{"type":"reasoning","id":"rs_1"}`),
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"plan"}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":"check"}`,
		itemEvent("done", 0, reasoningItem),
		itemEvent("done", 1, `{"type":"brand_new","id":7,"arguments":{"a":1}}`),
	}
	events = append(events, textItem(2, "m1", "commentary", "Looking.")...)
	events = append(events, textItem(3, "m2", "final_answer", "Xong rồi.")...)
	s := newResponsesServer(t, sse(append(events, completed)...), sse(completed))
	p := s.provider(t)
	res, evs, err := generate(t, p, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Looking.\n\nXong rồi."; res.Content != want {
		t.Fatalf("content = %q, want %q", res.Content, want)
	}
	if got := thoughtText(evs); got != "plan\n\ncheck" {
		t.Fatalf("thoughts = %q", got)
	}
	want := agent.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, CacheReadTokens: 4, CacheWriteTokens: 2}
	if res.Usage != want {
		t.Fatalf("usage = %+v, want %+v", res.Usage, want)
	}

	// The next request puts every item back in place.
	if _, _, err := generate(t, p, context.Background(), nil,
		history.Message{Role: "assistant", Content: res.Content, ProviderMeta: res.ProviderMeta}); err != nil {
		t.Fatal(err)
	}
	wantJSON(t, s.reqs[1]["input"], `[`+reasoningItem+`,
		{"type":"message","id":"m1","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"Looking.","annotations":[]}]},
		{"type":"message","id":"m2","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"Xong rồi.","annotations":[]}]}]`)
}

// A tool loop on a reasoning model: the second request must carry the first
// response's reasoning, then the call, then its result.
func TestResponses_ToolLoopReplaysReasoning(t *testing.T) {
	call := `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":1}","status":"completed"}`
	s := newResponsesServer(t,
		sse(itemEvent("done", 0, reasoningItem), itemEvent("added", 1, `{"type":"function_call"}`), itemEvent("done", 1, call), completed),
		sse(append(textItem(0, "m1", "", "done"), completed)...))
	reg := tools.NewRegistry()
	reg.Register(toolsfake.NewTool("lookup").WithResult("42"))
	al := agent.NewAgentLoop(history.NewInMemSessionManager("sys"), reg, s.provider(t))
	got, err := al.RunIteration(context.Background(), "s", "go")
	if err != nil || got != "done" {
		t.Fatalf("run = %q, %v", got, err)
	}
	input := s.reqs[1]["input"].([]any)
	wantJSON(t, input[len(input)-3:], `[`+reasoningItem+`,
		{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":1}"},
		{"type":"function_call_output","call_id":"call_1","output":"42"}]`)
}

// A turn that was edited, or came from elsewhere, goes out without reasoning.
func TestResponses_NoReplayWhenTheTurnDoesNotMatch(t *testing.T) {
	s := newResponsesServer(t)
	p := s.provider(t)
	items := []storedItem{
		{Type: "reasoning", Item: json.RawMessage(reasoningItem)},
		{Type: "message", ID: "m", Len: 2},
		{Type: "function_call", ID: "fc", CallID: "c"},
	}
	calls := []history.ToolCall{{ID: "c", Name: "t", Arguments: "{}"}}
	meta := p.encodeItems(items, "ok")
	if got, ok := p.replayItems(&history.Message{Content: "ok", ToolCalls: calls, ProviderMeta: meta}); !ok || len(got) != 3 {
		t.Fatalf("unchanged turn: %v, %v", got, ok)
	}
	other, _ := New("", "gpt-6-astra", WithBaseURL("https://other.example/v1"), WithAPI(APIResponses))
	smaller, _ := New("", "gpt-6-luna", WithBaseURL(s.URL+"/v1"), WithAPI(APIResponses))
	chat, _ := NewCompat("", "m", s.URL+"/v1")
	for name, m := range map[string]history.Message{
		"edited text":   {Content: "no", ToolCalls: calls, ProviderMeta: meta},
		"dropped call":  {Content: "ok", ProviderMeta: meta},
		"added call":    {Content: "ok", ToolCalls: append(calls[:1:1], history.ToolCall{ID: "d"}), ProviderMeta: meta},
		"chat meta":     {Content: "ok", ToolCalls: calls, ProviderMeta: chat.encodeReasoning("r")},
		"other vendor":  {Content: "ok", ToolCalls: calls, ProviderMeta: []byte("not json")},
		"other model":   {Content: "ok", ToolCalls: calls, ProviderMeta: smaller.encodeItems(items, "ok")},
		"other gateway": {Content: "ok", ToolCalls: calls, ProviderMeta: other.encodeItems(items, "ok")},
	} {
		if got, ok := p.replayItems(&m); ok {
			t.Errorf("%s: replayed %v", name, got)
		}
	}
	if got := chat.reasoningFor(meta); got != "" {
		t.Errorf("Chat Completions read Responses state: %q", got)
	}
	if got := p.encodeItems(items[:1], ""); got != nil {
		t.Errorf("reasoning with nothing after it was kept: %s", got)
	}
	if got := p.encodeItems(items[1:], "ok"); got != nil {
		t.Errorf("state that adds nothing was kept: %s", got)
	}
}

// Beside a structured answer, a remark must not end up in the JSON.
func TestResponses_CommentStaysOutOfStructuredAnswer(t *testing.T) {
	events := append([]string{itemEvent("done", 0, reasoningItem)}, textItem(1, "m1", "commentary", "Let me see.")...)
	events = append(events, textItem(2, "m2", "final_answer", `{"a":1}`)...)
	s := newResponsesServer(t, sse(append(events, completed)...), sse(completed))
	p := s.provider(t)
	ctx := agent.WithStructuredOutput(context.Background(), agent.StructuredOutput{Schema: map[string]any{"type": "object"}})
	res, evs, err := generate(t, p, ctx, nil)
	if err != nil || res.Content != `{"a":1}` || thoughtText(evs) != "Let me see." {
		t.Fatalf("result = %+v, thoughts %q, %v", res, thoughtText(evs), err)
	}
	// It is still part of the turn, so it and the reasoning go back.
	if _, _, err := generate(t, p, ctx, nil,
		history.Message{Role: "assistant", Content: res.Content, ProviderMeta: res.ProviderMeta}); err != nil {
		t.Fatal(err)
	}
	wantJSON(t, s.reqs[1]["input"], `[`+reasoningItem+`,
		{"type":"message","id":"m1","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"Let me see.","annotations":[]}]},
		{"type":"message","id":"m2","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"{\"a\":1}","annotations":[]}]}]`)
}

func TestResponses_EarlyEnds(t *testing.T) {
	whole := itemEvent("done", 0, `{"type":"function_call","call_id":"c1","name":"a","arguments":"{}","status":"completed"}`)
	incomplete := func(reason string) string {
		return `{"type":"response.incomplete","response":{"usage":{"output_tokens":9},"incomplete_details":{"reason":"` + reason + `"}}}`
	}
	for _, tt := range []struct {
		name   string
		body   string
		want   error
		calls  int
		reason agent.LimitReason
	}{
		{"no end", sse(whole), io.ErrUnexpectedEOF, 0, ""},
		{"empty body", "", io.ErrUnexpectedEOF, 0, ""},
		{"cap", sse(whole, incomplete("max_output_tokens")), agent.ErrLLMTruncated, 1, ""},
		{"cap in a started call", sse(whole, itemEvent("added", 1, `{"type":"function_call"}`), incomplete("max_output_tokens")),
			agent.ErrLLMTruncated, 1, agent.LimitReasonIncompleteToolUse},
		{"cap in arguments", sse(whole, itemEvent("done", 1, `{"type":"function_call","call_id":"c2","name":"a","arguments":"{\"q"}`), incomplete("max_output_tokens")),
			agent.ErrLLMTruncated, 1, agent.LimitReasonIncompleteToolUse},
		{"filter", sse(incomplete("content_filter")), agent.ErrLLMContentBlocked, 0, ""},
		{"refusal", sse(`{"type":"response.refusal.delta","delta":"I can't."}`, completed), agent.ErrLLMContentBlocked, 0, ""},
		{"rate limit", sse(`{"type":"error","code":"rate_limit_exceeded","message":"m"}`), agent.ErrLLMRateLimited, 0, ""},
		{"nested error", sse(`{"type":"error","error":{"code":"server_is_overloaded","message":"m"}}`), agent.ErrLLMOverloaded, 0, ""},
		{"failed", sse(`{"type":"response.failed","response":{"error":{"code":"insufficient_quota","message":"m"}}}`), agent.ErrLLMAuth, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, evs, err := generate(t, newResponsesServer(t, tt.body).provider(t), context.Background(), nil)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if len(res.ToolCalls) != tt.calls || res.ProviderMeta != nil {
				t.Fatalf("result = %+v, want %d calls and no state", res, tt.calls)
			}
			for _, ev := range evs {
				if l, ok := ev.Payload.(agent.LimitExhaustedEvent); ok && (l.Reason != tt.reason || l.Used != 9) {
					t.Fatalf("limit event = %+v, want reason %q", l, tt.reason)
				}
			}
		})
	}
}

func TestResponses_HTTPErrors(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
		want   error
	}{
		{429, `{"error":{"message":"slow","code":"rate_limit_exceeded"}}`, agent.ErrLLMRateLimited},
		{429, `{"error":{"message":"pay","code":"insufficient_quota"}}`, agent.ErrLLMAuth},
		{401, `<html>`, agent.ErrLLMAuth},
		{503, ``, agent.ErrLLMOverloaded},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(tt.status)
			_, _ = io.WriteString(w, tt.body)
		}))
		p := (&responsesServer{Server: srv}).provider(t)
		_, _, err := generate(t, p, context.Background(), nil)
		srv.Close()
		var ra interface{ RetryAfter() time.Duration }
		if !errors.Is(err, tt.want) || !errors.As(err, &ra) || ra.RetryAfter() != 7*time.Second {
			t.Errorf("%d %s: err = %v, want %v after 7s", tt.status, tt.body, err, tt.want)
		}
	}
}
