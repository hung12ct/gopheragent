package openai

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/sashabaranov/go-openai"
)

// toolCallChunk renders one streamed tool-call delta.
func toolCallChunk(index int, id, name, args string) string {
	return `{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":` +
		strconv.Itoa(index) + `,"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":"` + args + `"}}]}}]}`
}

const toolCallsStop = `{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`

func TestGenerateStream_UsageReportsCachedTokens(t *testing.T) {
	p := streamProvider(t,
		`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`,
		`{"id":"1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":2,"total_tokens":102,"prompt_tokens_details":{"cached_tokens":64}}}`,
	)
	res, _, err := runStream(t, p)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if res.Usage.PromptTokens != 100 || res.Usage.CacheReadTokens != 64 {
		t.Fatalf("usage = %+v, want prompt 100 with 64 cached", res.Usage)
	}
}

func TestGenerateStream_StatusErrorCarriesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"slow down","type":"rate_limit_exceeded"}}`)
	}))
	t.Cleanup(srv.Close)
	p, err := NewCompat("test-key", "gpt-test", srv.URL+"/v1")
	if err != nil {
		t.Fatalf("NewCompat: %v", err)
	}
	_, _, err = runStream(t, p)
	var ra interface{ RetryAfter() time.Duration }
	if !errors.As(err, &ra) || ra.RetryAfter() != 2*time.Second {
		t.Fatalf("want RetryAfter 2s, got %v", err)
	}
	var apiErr *openai.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatusCode != http.StatusTooManyRequests {
		t.Fatalf("SDK error lost: %v", err)
	}
}

func TestGenerateStream_EmptyToolArgsBecomeEmptyObject(t *testing.T) {
	p := streamProvider(t, toolCallChunk(0, "call_1", "ping", ""), toolCallsStop)
	res, _, err := runStream(t, p)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ArgsJSON != "{}" {
		t.Fatalf("want one call with {} args, got %+v", res.ToolCalls)
	}
}

func TestGenerateStream_EmptyOrRepeatedToolCallIDsMadeUnique(t *testing.T) {
	p := streamProvider(t,
		toolCallChunk(0, "", "f", "{}"),
		toolCallChunk(1, "dup", "f", "{}"),
		toolCallChunk(2, "dup", "f", "{}"),
		toolCallsStop,
	)
	res, _, err := runStream(t, p)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if len(res.ToolCalls) != 3 {
		t.Fatalf("want 3 calls, got %+v", res.ToolCalls)
	}
	seen := map[string]bool{}
	for _, c := range res.ToolCalls {
		if c.ID == "" || seen[c.ID] {
			t.Fatalf("ids must be non-empty and unique, got %+v", res.ToolCalls)
		}
		seen[c.ID] = true
	}
	if res.ToolCalls[1].ID != "dup" {
		t.Fatalf("the first holder of an id keeps it, got %q", res.ToolCalls[1].ID)
	}
}

// Compatible servers number every parallel call 0, or send no index at all.
func TestGenerateStream_CallsSharingAnIndexStaySeparate(t *testing.T) {
	noIndex := func(chunk string) string { return strings.ReplaceAll(chunk, `"index":0,"id"`, `"id"`) }
	for name, form := range map[string]func(string) string{
		"same index": func(c string) string { return c },
		"no index":   noIndex,
	} {
		t.Run(name, func(t *testing.T) {
			p := streamProvider(t,
				form(toolCallChunk(0, "a", "f", `{\"x\":`)),
				form(toolCallChunk(0, "", "", `1}`)),
				form(toolCallChunk(0, "b", "g", `{\"x\":`)),
				form(toolCallChunk(0, "", "", `2}`)),
				toolCallsStop,
			)
			res, _, err := runStream(t, p)
			if err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
			want := []agent.PendingToolCall{{ID: "a", Name: "f", ArgsJSON: `{"x":1}`}, {ID: "b", Name: "g", ArgsJSON: `{"x":2}`}}
			if !reflect.DeepEqual(res.ToolCalls, want) {
				t.Fatalf("calls = %+v, want %+v", res.ToolCalls, want)
			}
		})
	}
}

// Some servers repeat the ID and name on every fragment, others make up a
// new ID per fragment; neither starts another call.
func TestGenerateStream_FragmentsOfOneCallStayMerged(t *testing.T) {
	for name, second := range map[string]string{
		"id and name repeated": toolCallChunk(0, "a", "f", `1}`),
		"new id without name":  toolCallChunk(0, "z", "", `1}`),
	} {
		t.Run(name, func(t *testing.T) {
			res, _, err := runStream(t, streamProvider(t, toolCallChunk(0, "a", "f", `{\"x\":`), second, toolCallsStop))
			if err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
			if len(res.ToolCalls) != 1 || res.ToolCalls[0].ArgsJSON != `{"x":1}` {
				t.Fatalf("calls = %+v, want one with {\"x\":1}", res.ToolCalls)
			}
		})
	}
}

func TestGenerateStream_InterleavedCallsKeepIndexOrder(t *testing.T) {
	res, _, err := runStream(t, streamProvider(t,
		toolCallChunk(1, "b", "g", `{\"x\":`),
		toolCallChunk(0, "a", "f", `{\"x\":`),
		toolCallChunk(1, "", "", `2}`),
		toolCallChunk(0, "", "", `1}`),
		toolCallsStop,
	))
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if len(res.ToolCalls) != 2 || res.ToolCalls[0].ArgsJSON != `{"x":1}` || res.ToolCalls[1].ArgsJSON != `{"x":2}` {
		t.Fatalf("calls = %+v, want a then b", res.ToolCalls)
	}
}
