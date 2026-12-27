package localserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGuard(t *testing.T) {
	h := Guard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	const local = "localhost:8888"
	cases := []struct {
		name, method, host, path string
		header                   map[string]string
		ok                       bool
	}{
		{"curl", "POST", local, "/api/approve", nil, true},
		{"own page", "POST", local, "/api/approve", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://localhost:8888"}, true},
		{"own page, old browser", "POST", "127.0.0.1:8888", "/api/approve", map[string]string{"Origin": "http://127.0.0.1:8888"}, true},
		{"ipv6 loopback", "GET", "[::1]:8888", "/", nil, true},
		{"typed address", "GET", local, "/", map[string]string{"Sec-Fetch-Site": "none"}, true},
		{"link to the front page", "GET", local, "/", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, true},
		{"front page in a frame", "GET", local, "/", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, false},
		{"other site posts", "POST", local, "/api/approve", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, false},
		{"other site posts, old browser", "POST", local, "/api/approve", map[string]string{"Origin": "https://evil.example"}, false},
		{"image that starts a chat", "GET", local, "/api/chat", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"}, false},
		{"link that starts a chat", "GET", local, "/api/chat", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}, false},
		{"page on another local port", "GET", local, "/api/chat", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://localhost:3000"}, false},
		{"opaque origin", "POST", local, "/api/approve", map[string]string{"Origin": "null"}, false},
		{"rebound name", "GET", "evil.example:8888", "/api/chat", map[string]string{"Sec-Fetch-Site": "same-origin"}, false},
		{"misleading name", "GET", "localhost.evil.example", "/", nil, false},
		{"no host", "GET", "", "/", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Host = tc.host
			for k, v := range tc.header {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if got := w.Code == http.StatusOK; got != tc.ok {
				t.Fatalf("status = %d, want allowed = %v", w.Code, tc.ok)
			}
			if got := w.Header().Get("X-Frame-Options"); got != "DENY" {
				t.Fatalf("X-Frame-Options = %q, want DENY", got)
			}
		})
	}
}
