package builtin

import (
	"context"
	"net"
	"strings"
	"testing"
)

func TestIsPrivateIP_BlocksUnspecified(t *testing.T) {
	for _, s := range []string{"::", "0.0.0.0", "::ffff:127.0.0.1", "169.254.169.254"} {
		if !isPrivateIP(net.ParseIP(s)) {
			t.Errorf("isPrivateIP(%s) = false, want true", s)
		}
	}
	if isPrivateIP(net.ParseIP("93.184.216.34")) {
		t.Error("public address reported as private")
	}
}

func TestSSRFSafeTransport_IgnoresEnvironmentProxy(t *testing.T) {
	if newSSRFSafeTransport(nil).Proxy != nil {
		t.Fatal("transport must not inherit a proxy: the dialer would only see the proxy address")
	}
}

func TestSSRFSafeTransport_BlocksUnspecifiedLiteral(t *testing.T) {
	_, err := newSSRFSafeTransport(nil).DialContext(context.Background(), "tcp", "[::]:80")
	if err == nil || !strings.Contains(err.Error(), "SSRF blocked") {
		t.Fatalf("expected SSRF block for [::], got err=%v", err)
	}
}

// The hostname passed to dialValidated does not resolve, so a successful
// connection proves the dialer used the validated IP and never re-resolved.
func TestDialValidated_DialsIPNotHostname(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	addrs := []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}
	conn, err := dialValidated(context.Background(), &net.Dialer{}, "tcp", "rebind.invalid", port, addrs)
	if err != nil {
		t.Fatalf("dialValidated: %v", err)
	}
	_ = conn.Close()

	if _, err := dialValidated(context.Background(), &net.Dialer{}, "tcp", "rebind.invalid", port, nil); err == nil {
		t.Fatal("expected error for empty address list")
	}
}

func TestIsPrivateIP_ReservedAndEmbeddedRanges(t *testing.T) {
	for _, s := range []string{
		"198.18.0.1", "198.19.255.255", "192.0.0.8",
		"fec0::1", "ff02::1", "2001:db8::1", "100::1",
		"::127.0.0.1",
		"64:ff9b::a9fe:a9fe", // NAT64 of 169.254.169.254
		"64:ff9b::10.0.0.1",
		"64:ff9b:1::1",
		"2002:7f00:1::", // 6to4 of 127.0.0.1
		"2001:0:4136:e378:8000:63bf:3fff:fdd2",
	} {
		if !isPrivateIP(net.ParseIP(s)) {
			t.Errorf("isPrivateIP(%s) = false, want true", s)
		}
	}
	for _, s := range []string{
		"8.8.8.8", "192.0.1.1", "198.17.255.255", "198.20.0.1",
		"2606:4700:4700::1111", "2001:4860:4860::8888",
		"64:ff9b::8.8.8.8", // how a public IPv4 host looks behind NAT64
	} {
		if isPrivateIP(net.ParseIP(s)) {
			t.Errorf("isPrivateIP(%s) = true, want false", s)
		}
	}
}
