package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

// bodyProvider returns a Provider whose endpoint answers with body verbatim
// and then ends the response cleanly.
func bodyProvider(t *testing.T, body string) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	p, err := NewCompat("test-key", "gpt-test", srv.URL+"/v1")
	if err != nil {
		t.Fatalf("NewCompat: %v", err)
	}
	return p
}

const (
	helloChunk = `data: {"id":"1","choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n"
	stopChunk  = `data: {"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
)

// A proxy that closes the stream cleanly mid-answer leaves no transport
// error; the prefix must not pass for the whole reply.
func TestGenerateStream_CutStreamIsAnError(t *testing.T) {
	for name, body := range map[string]string{
		"mid text":      helloChunk,
		"mid tool call": "data: " + toolCallChunk(0, "call_1", "search", `{\"q\":`) + "\n\n",
		"nothing sent":  "",
		"text quoting the terminator": `data: {"id":"1","choices":[{"index":0,"delta":{"content":"data: [DONE]"}}]}` +
			"\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			res, _, err := runStream(t, bodyProvider(t, body))
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
			}
			if len(res.ToolCalls) != 0 {
				t.Fatalf("a cut tool call must not be returned: %+v", res.ToolCalls)
			}
			if name == "mid text" && res.Content != "hello" {
				t.Fatalf("partial content = %q, want hello", res.Content)
			}
		})
	}
}

// Either sign of the end is enough: some servers send no [DONE], others no
// finish reason.
func TestGenerateStream_CompleteStreamEndings(t *testing.T) {
	for name, body := range map[string]string{
		"finish reason without DONE":    helloChunk + stopChunk,
		"DONE without finish reason":    helloChunk + "data: [DONE]\n\n",
		"DONE without space or newline": helloChunk + "data:[DONE]",
		"DONE with CRLF":                helloChunk + "data: [DONE]\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			res, _, err := runStream(t, bodyProvider(t, body))
			if err != nil || res.Content != "hello" {
				t.Fatalf("content %q, err %v; want hello and no error", res.Content, err)
			}
		})
	}
}

func TestGenerateStream_MidStreamErrorIsClassified(t *testing.T) {
	const withChoices = `data: {"id":"1","error":{"code":%d,"message":"upstream said no"},"choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}]}` + "\n\n"
	const bare = `data: {"error":{"code":%d,"message":"upstream said no"}}` + "\n\n"
	for name, format := range map[string]string{"error beside choices": withChoices, "error alone": bare} {
		for code, want := range map[int]error{
			http.StatusTooManyRequests:    agent.ErrLLMRateLimited,
			http.StatusServiceUnavailable: agent.ErrLLMOverloaded,
			http.StatusUnauthorized:       agent.ErrLLMAuth,
		} {
			t.Run(fmt.Sprintf("%s/%d", name, code), func(t *testing.T) {
				_, _, err := runStream(t, bodyProvider(t, helloChunk+fmt.Sprintf(format, code)+"data: [DONE]\n\n"))
				if !errors.Is(err, want) {
					t.Fatalf("err = %v, want %v", err, want)
				}
			})
		}
	}
}

func TestGenerateStream_NullErrorFieldIsIgnored(t *testing.T) {
	body := `data: {"id":"1","error":null,"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"stop"}]}` + "\n\n"
	res, _, err := runStream(t, bodyProvider(t, body))
	if err != nil || res.Content != "hello" {
		t.Fatalf("content %q, err %v; want hello and no error", res.Content, err)
	}
}

// A 200 whose body is some other JSON object is not a stream.
func TestGenerateStream_ForeignJSONBodyIsAnError(t *testing.T) {
	if _, _, err := runStream(t, bodyProvider(t, `{"detail":"nope"}`+"\n")); err == nil {
		t.Fatal("want an error")
	}
}

func TestGenerateStream_CancelIsNotACutStream(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, helloChunk)
		w.(http.Flusher).Flush()
		close(started)
		<-release
	}))
	defer srv.Close()
	defer close(release)
	p, err := NewCompat("", "m", srv.URL+"/v1")
	if err != nil {
		t.Fatalf("NewCompat: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	ch := make(chan agent.StreamEvent, 8)
	if _, err := p.GenerateStream(ctx, nil, nil, ch); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
