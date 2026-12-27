package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hung12ct/gopheragent/internal/textcut"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// HTTPRequestTool performs arbitrary HTTP calls on behalf of the agent.
// Unlike ReadURLTool, it returns the raw response body (not HTML→text),
// making it suitable for JSON APIs and webhook calls.
//
// Guardrails layered on every request:
//   - SSRF protection (always on): connections to private, loopback, and
//     link-local addresses (incl. 169.254.169.254 cloud metadata) are blocked
//     after DNS resolution to defeat rebinding attacks.
//   - an optional host allowlist further restricts which hostnames may be
//     called, redirect targets included; hosts in the allowlist also bypass
//     the SSRF IP check.
//   - method whitelist: GET / HEAD / POST / PUT / PATCH / DELETE
//   - configurable client timeout and body size cap
//   - at most 10 redirects; one that leaves the original host does not carry
//     the caller's headers, which may hold an API key
//
// Non-GET/HEAD methods trigger RequiresConfirmation() so the HITL layer
// can gate mutating calls.
type HTTPRequestTool struct {
	transport    *http.Transport // rebuilt when allowedHosts changes
	timeout      time.Duration
	allowedHosts map[string]bool
	maxBytes     int64
}

// NewHTTPRequestTool returns a tool configured with sensible defaults:
// 15s request timeout, 1 MiB response cap, SSRF protection enabled,
// no host allowlist.
func NewHTTPRequestTool() *HTTPRequestTool {
	return &HTTPRequestTool{
		transport: newSSRFSafeTransport(nil),
		timeout:   15 * time.Second,
		maxBytes:  1 << 20,
	}
}

// httpClient builds an http.Client from the current timeout and transport.
// Called per-Execute so WithTimeout / WithAllowedHosts changes are always
// reflected without races.
func (t *HTTPRequestTool) httpClient() *http.Client {
	return &http.Client{Timeout: t.timeout, Transport: t.transport, CheckRedirect: t.checkRedirect}
}

// maxHTTPRedirects is net/http's own limit, which a custom CheckRedirect
// replaces.
const maxHTTPRedirects = 10

// checkRedirect applies to each hop what Execute checked for the first URL.
func (t *HTTPRequestTool) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxHTTPRedirects {
		return fmt.Errorf("tools: stopped after %d redirects", maxHTTPRedirects)
	}
	if err := t.checkHost(req.URL); err != nil {
		return fmt.Errorf("redirect refused: %w", err)
	}
	if !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
		keepNeutralHeaders(req.Header)
	}
	return nil
}

// checkHost refuses a URL whose host is not in the allowlist, if there is one.
func (t *HTTPRequestTool) checkHost(u *url.URL) error {
	if t.allowedHosts != nil && !t.allowedHosts[strings.ToLower(u.Hostname())] {
		return fmt.Errorf("tools: host %q is not in the allowlist", u.Hostname())
	}
	return nil
}

// keepNeutralHeaders drops every header that could carry a credential.
// net/http strips only the standard ones (Authorization, Cookie), not the
// likes of X-Api-Key, so this keeps a known-harmless few instead.
func keepNeutralHeaders(h http.Header) {
	for k := range h {
		switch k {
		case "Accept", "Accept-Language", "Content-Type", "User-Agent":
		default:
			delete(h, k)
		}
	}
}

// WithTimeout overrides the HTTP client timeout.
func (t *HTTPRequestTool) WithTimeout(d time.Duration) *HTTPRequestTool {
	t.timeout = d
	return t
}

// WithMaxBytes caps response body size (truncated past the limit).
// n <= 0 resets to the 1 MiB default.
func (t *HTTPRequestTool) WithMaxBytes(n int64) *HTTPRequestTool {
	if n <= 0 {
		t.maxBytes = 1 << 20
	} else {
		t.maxBytes = min(n, math.MaxInt64-1) // one byte more is read
	}
	return t
}

// WithAllowedHosts restricts the tool to only call the given hostnames
// (exact match, case-insensitive); a redirect to any other host fails the
// call. Hosts in the list also bypass the SSRF
// IP-range check, so you can safely allowlist internal endpoints that would
// otherwise be blocked (e.g. "127.0.0.1" in tests, or a known internal API).
// Leaving this unset allows any public host while still blocking private IPs.
func (t *HTTPRequestTool) WithAllowedHosts(hosts ...string) *HTTPRequestTool {
	m := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		m[strings.ToLower(h)] = true
	}
	t.allowedHosts = m
	// Rebuild transport so the new skip-list is wired into the SSRF dialer.
	t.transport = newSSRFSafeTransport(m)
	return t
}

const httpRequestName = "http_request"
const httpRequestDescription = "Make an HTTP request to an external URL. Returns {status, headers, body, truncated}. Use for calling JSON APIs or webhooks. For reading human-readable web pages, prefer read_url."

// Descriptor returns metadata for http_request. RequiresConfirmation is true
// because HTTP calls can have side effects (POST/DELETE/etc.) and can
// exfiltrate data; HITL operators decide. GET-only usage can override by
// wrapping the tool in middleware.
func (t *HTTPRequestTool) Descriptor() tools.ToolDescriptor {
	return tools.ToolDescriptor{
		Name:        httpRequestName,
		Description: httpRequestDescription,
		Parameters: tools.ToolSchema{
			Type: "object",
			Properties: map[string]any{
				"url": map[string]any{
					"type":        "string",
					"description": "Absolute HTTP(S) URL.",
				},
				"method": map[string]any{
					"type":        "string",
					"description": "HTTP method (GET, HEAD, POST, PUT, PATCH, DELETE). Defaults to GET.",
					"enum":        []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"},
				},
				"headers": map[string]any{
					"type":        "object",
					"description": "Optional request headers as a flat string→string map.",
				},
				"body": map[string]any{
					"type":        "string",
					"description": "Optional request body (send JSON as a string). Ignored for GET/HEAD.",
				},
			},
			Required: []string{"url"},
		},
		RequiresConfirmation: true,
		Display:              tools.DefaultDisplay(httpRequestName, httpRequestDescription),
	}
}

func (t *HTTPRequestTool) Execute(ctx context.Context, argsJSON string) (tools.Result, error) {
	var args struct {
		URL     string            `json:"url"`
		Method  string            `json:"method"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return tools.Result{}, fmt.Errorf("tools: invalid arguments: %w", err)
	}

	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost,
		http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return tools.Result{}, fmt.Errorf("tools: method %q is not permitted", method)
	}

	u, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return tools.Result{}, fmt.Errorf("tools: only http(s) URLs are permitted, got %q", u.Scheme)
	}
	if err := t.checkHost(u); err != nil {
		return tools.Result{}, err
	}

	var body io.Reader
	if args.Body != "" && method != http.MethodGet && method != http.MethodHead {
		body = bytes.NewBufferString(args.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: build request: %w", err)
	}
	for k, v := range args.Headers {
		req.Header.Set(k, v)
	}
	// Default User-Agent keeps the tool identifiable in server logs.
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "gopheragent-http-tool/1.0")
	}

	start := time.Now()
	resp, err := t.httpClient().Do(req)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: request failed: %w", err)
	}
	defer resp.Body.Close()

	cap := t.maxBytes
	if cap <= 0 {
		cap = 1 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, cap+1))
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: read response: %w", err)
	}
	truncated := false
	if int64(len(raw)) > cap {
		raw = textcut.TrimPartialRune(raw[:cap])
		truncated = true
	}

	// Flatten headers to the first value per key — good enough for LLM
	// consumption and keeps the payload small.
	flatHeaders := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		if len(v) > 0 {
			flatHeaders[k] = v[0]
		}
	}

	envelope := map[string]any{
		"status":       resp.StatusCode,
		"headers":      flatHeaders,
		"body":         string(raw),
		"truncated":    truncated,
		"elapsed_ms":   time.Since(start).Milliseconds(),
		"final_url":    resp.Request.URL.String(),
		"content_type": resp.Header.Get("Content-Type"),
	}
	out, err := json.Marshal(envelope)
	if err != nil {
		return tools.Result{}, fmt.Errorf("tools: marshal: %w", err)
	}
	return tools.Text(string(out)), nil
}
