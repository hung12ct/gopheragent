// Package localserver serves an example's web UI to this machine only.
//
// The examples have no login, so their one line of defense is who can reach
// them. Listening on loopback keeps other machines out. It does not keep out
// web pages open in the same browser, which can send requests to localhost
// too, so Guard refuses those.
package localserver

import (
	"net"
	"net/http"
	"net/url"
)

// ListenAndServe serves h, behind Guard, on the loopback interface.
func ListenAndServe(port string, h http.Handler) error {
	return http.ListenAndServe(net.JoinHostPort("127.0.0.1", port), Guard(h))
}

// Guard refuses requests that a web page of another origin made, and those
// whose Host is not this machine (DNS rebinding: a foreign name pointed at
// 127.0.0.1), and forbids framing, so no page can lay this one invisibly under
// its own buttons. Clients that are not browsers, such as curl, pass. So does
// following a link to the front page.
//
// A browser too old to send Sec-Fetch-Site (before 2023) sends nothing that
// tells a foreign <img> from curl, so there a GET can still get through.
func Guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		if !isLoopback(r.Host) || (!sameOrigin(r) && !opensFrontPage(r)) {
			http.Error(w, "this server only answers its own page on this machine", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func isLoopback(hostport string) bool {
	u, err := url.Parse("http://" + hostport)
	if err != nil {
		return false
	}
	name := u.Hostname()
	return name == "localhost" || net.ParseIP(name).IsLoopback()
}

// sameOrigin reads Sec-Fetch-Site, which browsers also send with GETs that
// carry no Origin (an <img>), and Origin where it is missing.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none": // none: typed in, or a bookmark
		return true
	case "":
		origin := r.Header.Get("Origin")
		return origin == "" || origin == "http://"+r.Host
	}
	return false
}

func opensFrontPage(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == "/" &&
		r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
}
