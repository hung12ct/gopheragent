package builtin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPRequestTool_GETReturnsBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// allowedHosts includes 127.0.0.1 so the SSRF guard lets the local test
	// server through — this is intentional for tests only.
	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1")
	out, err := tool.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var env struct {
		Status    int    `json:"status"`
		Body      string `json:"body"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(out.Text), &env); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if env.Status != 200 {
		t.Fatalf("status: %d", env.Status)
	}
	if env.Body != `{"ok":true}` {
		t.Fatalf("body: %q", env.Body)
	}
	if env.Truncated {
		t.Fatal("unexpected truncation")
	}
}

func TestHTTPRequestTool_PostForwardsBodyAndHeaders(t *testing.T) {
	var gotBody string
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotHeader = r.Header.Get("X-Test")
		w.WriteHeader(201)
	}))
	defer srv.Close()

	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1")
	args := `{"url":"` + srv.URL + `","method":"POST","body":"hi","headers":{"X-Test":"v"}}`
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var env struct {
		Status int `json:"status"`
	}
	_ = json.Unmarshal([]byte(out.Text), &env)
	if env.Status != 201 {
		t.Fatalf("status: %d", env.Status)
	}
	if gotBody != "hi" {
		t.Fatalf("body: %q", gotBody)
	}
	if gotHeader != "v" {
		t.Fatalf("header: %q", gotHeader)
	}
}

func TestHTTPRequestTool_RejectsDisallowedMethod(t *testing.T) {
	tool := NewHTTPRequestTool()
	_, err := tool.Execute(context.Background(), `{"url":"https://example.com","method":"TRACE"}`)
	if err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("expected method not permitted, got %v", err)
	}
}

func TestHTTPRequestTool_RejectsNonHTTPScheme(t *testing.T) {
	tool := NewHTTPRequestTool()
	_, err := tool.Execute(context.Background(), `{"url":"file:///etc/passwd"}`)
	if err == nil || !strings.Contains(err.Error(), "http(s)") {
		t.Fatalf("expected scheme rejection, got %v", err)
	}
}

func TestHTTPRequestTool_HostAllowlistBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()

	tool := NewHTTPRequestTool().WithAllowedHosts("only.example.com")
	_, err := tool.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected allowlist block, got %v", err)
	}
}

func TestHTTPRequestTool_TruncatesLargeBody(t *testing.T) {
	big := strings.Repeat("a", 2000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(big))
	}))
	defer srv.Close()

	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1").WithMaxBytes(100)
	out, err := tool.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var env struct {
		Body      string `json:"body"`
		Truncated bool   `json:"truncated"`
	}
	_ = json.Unmarshal([]byte(out.Text), &env)
	if !env.Truncated {
		t.Fatal("expected truncation flag")
	}
	if len(env.Body) != 100 {
		t.Fatalf("body length: %d", len(env.Body))
	}
}

func TestHTTPRequestTool_RequiresConfirmation(t *testing.T) {
	tool := NewHTTPRequestTool()
	if !tool.Descriptor().RequiresConfirmation {
		t.Fatal("http_request should require confirmation")
	}
}

func TestHTTPRequestTool_SSRFBlocksPrivateIP(t *testing.T) {
	tool := NewHTTPRequestTool()
	cases := []string{
		`{"url":"http://169.254.169.254/latest/meta-data/"}`, // AWS/Azure/GCP metadata
		`{"url":"http://127.0.0.1/admin"}`,                   // loopback
		`{"url":"http://192.168.1.1/"}`,                      // RFC-1918
		`{"url":"http://10.0.0.1/"}`,                         // RFC-1918
	}
	for _, tc := range cases {
		_, err := tool.Execute(context.Background(), tc)
		if err == nil || !strings.Contains(err.Error(), "SSRF blocked") {
			t.Errorf("expected SSRF block for %s, got err=%v", tc, err)
		}
	}
}

func TestHTTPRequestTool_AllowedHostBypassesSSRF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()

	// With 127.0.0.1 explicitly allowlisted, the SSRF guard is bypassed for
	// that host — the request should succeed.
	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1")
	out, err := tool.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err != nil {
		t.Fatalf("expected success for allowlisted host, got: %v", err)
	}
	var env struct {
		Status int `json:"status"`
	}
	_ = json.Unmarshal([]byte(out.Text), &env)
	if env.Status != 200 {
		t.Fatalf("status: %d", env.Status)
	}
}

// redirectPair starts a server that redirects to a second one reached under
// another hostname, and reports the last request the second one received.
func redirectPair(t *testing.T, status int) (from *httptest.Server, target func() *http.Request) {
	t.Helper()
	var got *http.Request
	to := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
	}))
	t.Cleanup(to.Close)
	url := strings.Replace(to.URL, "127.0.0.1", "localhost", 1)
	from = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, url, status)
	}))
	t.Cleanup(from.Close)
	return from, func() *http.Request { return got }
}

func TestHTTPRequestTool_RedirectStaysInAllowlist(t *testing.T) {
	from, target := redirectPair(t, http.StatusFound)
	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1")
	// The dialer would stop a loopback target by itself; a public host is
	// what the allowlist must stop, so let this one through to the check.
	tool.transport = newSSRFSafeTransport(map[string]bool{"127.0.0.1": true, "localhost": true})

	_, err := tool.Execute(context.Background(), `{"url":"`+from.URL+`"}`)
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("redirect out of the allowlist: err = %v, want an allowlist error", err)
	}
	if target() != nil {
		t.Fatal("the host outside the allowlist was called")
	}
}

func TestHTTPRequestTool_RedirectToAnotherHostDropsCustomHeaders(t *testing.T) {
	from, target := redirectPair(t, http.StatusTemporaryRedirect)
	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1", "localhost")

	args := `{"url":"` + from.URL + `","method":"POST","body":"{}","headers":{"X-Api-Key":"k","Content-Type":"application/json"}}`
	if _, err := tool.Execute(context.Background(), args); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	got := target()
	if got == nil {
		t.Fatal("redirect between allowlisted hosts was not followed")
	}
	if v := got.Header.Get("X-Api-Key"); v != "" {
		t.Fatalf("X-Api-Key sent to another host: %q", v)
	}
	if v := got.Header.Get("Content-Type"); v != "application/json" {
		t.Fatalf("Content-Type = %q, want it kept for the resent body", v)
	}
}

func TestHTTPRequestTool_RedirectLoopStops(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Redirect(w, r, "/", http.StatusFound)
	}))
	defer srv.Close()
	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1")
	if _, err := tool.Execute(context.Background(), `{"url":"`+srv.URL+`"}`); err == nil {
		t.Fatal("expected an error for a redirect loop")
	}
	if calls != maxHTTPRedirects {
		t.Fatalf("server saw %d requests, want %d", calls, maxHTTPRedirects)
	}
}

func TestHTTPRequestTool_TruncationKeepsCharactersWhole(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("aếb"))
	}))
	defer srv.Close()
	tool := NewHTTPRequestTool().WithAllowedHosts("127.0.0.1").WithMaxBytes(3)
	out, err := tool.Execute(context.Background(), `{"url":"`+srv.URL+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Body      string `json:"body"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(out.Text), &env); err != nil || env.Body != "a" || !env.Truncated {
		t.Fatalf("got %+v, %v", env, err)
	}
}
