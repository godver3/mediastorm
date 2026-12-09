// Package stealthproxy reroutes an outbound indexer HTTP request through a
// configured proxy so the request presents the proxy's client profile
// (TLS/HTTP fingerprint, headers) instead of mediastorm's own.
//
// mediastorm cannot reproduce another tool's TLS fingerprint in-process (its Go
// crypto/tls stack is identifiable), so stealth routing hands the request to a
// separate proxy that runs on a matching runtime. The real indexer origin is
// carried in the X-FP-Upstream header; the proxy forwards there and applies the
// desired profile. Path and query are preserved.
package stealthproxy

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// UpstreamHeader names the header that carries the real indexer origin
// (scheme://host) to the proxy.
const UpstreamHeader = "X-FP-Upstream"

// Rewrite points req at the stealth proxy identified by proxyURL, recording the
// original scheme://host in the X-FP-Upstream header. The request path and
// query are preserved; any path prefix on proxyURL is prepended. It is a no-op
// when proxyURL is empty. It returns an error (and leaves req unchanged) when
// proxyURL is unparseable or req has no absolute target yet.
func Rewrite(req *http.Request, proxyURL string) error {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil
	}
	if req == nil || req.URL == nil {
		return fmt.Errorf("stealthproxy: nil request")
	}
	if req.URL.Scheme == "" || req.URL.Host == "" {
		return fmt.Errorf("stealthproxy: request target is not absolute: %q", req.URL.String())
	}
	p, err := url.Parse(proxyURL)
	if err != nil {
		return fmt.Errorf("stealthproxy: invalid proxy URL %q: %w", proxyURL, err)
	}
	if p.Scheme == "" || p.Host == "" {
		return fmt.Errorf("stealthproxy: proxy URL missing scheme or host: %q", proxyURL)
	}

	upstream := req.URL.Scheme + "://" + req.URL.Host
	req.Header.Set(UpstreamHeader, upstream)

	req.URL.Scheme = p.Scheme
	req.URL.Host = p.Host
	if prefix := strings.TrimRight(p.Path, "/"); prefix != "" {
		req.URL.Path = prefix + req.URL.Path
	}
	// Host header follows the (new) URL host for a proxied request.
	req.Host = ""
	return nil
}
