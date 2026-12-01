package requestsecurity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIPIgnoresForwardedHeadersFromUntrustedPeer(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.test", nil)
	req.RemoteAddr = "198.51.100.10:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := ClientIP(req); got != "198.51.100.10" {
		t.Fatalf("ClientIP() = %q, want TCP peer", got)
	}
}

func TestClientIPTrustsLoopbackProxy(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.test", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := ClientIP(req); got != "203.0.113.7" {
		t.Fatalf("ClientIP() = %q, want forwarded address", got)
	}
}

func TestIsLoopbackUsesRemoteAddressNotHostHeader(t *testing.T) {
	req := httptest.NewRequest("GET", "http://localhost", nil)
	req.RemoteAddr = "198.51.100.10:1234"
	if IsLoopback(req) {
		t.Fatal("spoofed Host header must not be treated as loopback")
	}
}

func TestValidateOutboundURLRejectsRestrictedDestinations(t *testing.T) {
	for _, rawURL := range []string{
		"http://127.0.0.1:7777/api/settings",
		"http://[::1]/health",
		"http://169.254.169.254/latest/meta-data/",
		"file:///etc/passwd",
	} {
		if err := ValidateOutboundURL(context.Background(), rawURL, nil); err == nil {
			t.Errorf("ValidateOutboundURL(%q) error = nil, want rejection", rawURL)
		}
	}
}

func TestValidateOutboundURLAllowsConfiguredRestrictedHost(t *testing.T) {
	policy := func(hostname, port string) bool { return hostname == "127.0.0.1" && port == "8080" }
	if err := ValidateOutboundURL(context.Background(), "http://127.0.0.1:8080/media", policy); err != nil {
		t.Fatalf("configured provider URL rejected: %v", err)
	}
	if err := ValidateOutboundURL(context.Background(), "http://127.0.0.1:7777/api/settings", policy); err == nil {
		t.Fatal("configured host on a different port was allowed")
	}
}

func TestValidateOutboundURLAllowsPublicLiteral(t *testing.T) {
	if err := ValidateOutboundURL(context.Background(), "https://192.0.2.1/media", nil); err != nil {
		t.Fatalf("public URL rejected: %v", err)
	}
}

func TestURLForLogRemovesCredentialsAndResourceData(t *testing.T) {
	got := URLForLog("https://user:password@example.com:8443/private/token/file.mkv?signature=secret#fragment")
	if got != "https://example.com:8443" {
		t.Fatalf("URLForLog() = %q", got)
	}
}

func TestTextForLogRedactsEmbeddedRequestURLs(t *testing.T) {
	message := `request failed: Get "https://user:password@api.example.com/private/file?token=secret&signature=signed": deadline exceeded`
	got := TextForLog(message)
	if got != `request failed: Get "https://api.example.com": deadline exceeded` {
		t.Fatalf("TextForLog() = %q", got)
	}
}

func TestClientIPIgnoresSpoofableForwardingEntries(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	// A same-host proxy that appends keeps the client's forged entry on the left.
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	if got := ClientIP(req); got != "203.0.113.9" {
		t.Fatalf("ClientIP = %q, want the proxy-observed 203.0.113.9", got)
	}
}

func TestIrohProxiedRequestsKeyedByPeerNotForwardedFor(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("X-Mediastorm-Iroh-Proxy", "1")
	req.Header.Set("X-Mediastorm-Iroh-Peer", "node-a")
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	if got := ClientIP(req); got != "127.0.0.1" {
		t.Fatalf("ClientIP = %q, want loopback for iroh traffic", got)
	}
	if got := RateLimitKey(req); got != "iroh:node-a" {
		t.Fatalf("RateLimitKey = %q, want iroh:node-a", got)
	}
	req.Header.Set("X-Forwarded-For", "7.7.7.7")
	if got := RateLimitKey(req); got != "iroh:node-a" {
		t.Fatalf("rotating X-Forwarded-For changed the key to %q", got)
	}
}
