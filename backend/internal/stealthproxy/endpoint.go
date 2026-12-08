package stealthproxy

import (
	"net"
	"net/url"
	"os"
	"strings"
)

// DefaultProxyURL is the loopback endpoint the built-in, mediastorm-managed
// stealth proxy listens on when no explicit UsenetStealth.ProxyURL is set. It is
// also what opted-in indexers route to by default, so routing never silently
// falls back to a direct connection (see Rewrite and the fail-closed call sites).
const DefaultProxyURL = "http://127.0.0.1:8191"

// DefaultEndpoint returns the managed proxy endpoint URL, honouring the
// MEDIASTORM_STEALTH_PROXY_URL override, else DefaultProxyURL.
func DefaultEndpoint() string {
	if v := strings.TrimSpace(os.Getenv("MEDIASTORM_STEALTH_PROXY_URL")); v != "" {
		return v
	}
	return DefaultProxyURL
}

// IsLoopback reports whether the endpoint URL targets the local host, i.e. a URL
// the mediastorm-managed proxy process can serve. A remote URL means the operator
// points at their own external proxy, which mediastorm must not try to spawn.
func IsLoopback(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// listenAddr derives the host:port the proxy binds to from an endpoint URL,
// defaulting host to 127.0.0.1 and port to 8191.
func listenAddr(endpoint string) string {
	host, port := "127.0.0.1", "8191"
	if u, err := url.Parse(strings.TrimSpace(endpoint)); err == nil && u.Host != "" {
		if h := u.Hostname(); h != "" {
			host = h
		}
		if p := u.Port(); p != "" {
			port = p
		}
	}
	return net.JoinHostPort(host, port)
}
