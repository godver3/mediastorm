package indexer

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/httpheaders"
	"novastream/internal/stealthproxy"
	"novastream/internal/urlredact"
)

// stealthCapsInterval bounds how often a stealth indexer performs a t=caps
// handshake. A real Prowlarr fetches an indexer's capabilities when it is added
// and then only occasionally; repeating caps on every search would itself be a
// tell, so we throttle to one handshake per indexer per interval.
const stealthCapsInterval = 6 * time.Hour

// maybeStealthCapsHandshake fires a one-off Newznab t=caps request through the
// stealth proxy for idx, at most once per stealthCapsInterval. A real
// Prowlarr/Radarr stack performs a caps handshake; mediastorm historically never
// did, which was a residual tell distinguishing it from an *arr stack. The
// request is best-effort and fully detached from the caller: its response is
// discarded, failures are ignored, and it never blocks or fails the search. It
// is a no-op unless the indexer opts into stealth caps and is actually routed
// through the proxy.
func (s *Service) maybeStealthCapsHandshake(idx config.IndexerConfig) {
	if s == nil || !idx.StealthCapsHandshakeEnabled() {
		return
	}
	if !s.stealthCapsDue(idx.Name) {
		return
	}
	// Fail closed like the search path: an opted-in indexer is only ever contacted
	// through the proxy, never directly. The endpoint is never empty for an
	// opted-in indexer (it falls back to the managed default).
	go s.doStealthCapsHandshake(idx, s.stealthProxyEndpoint())
}

// stealthCapsDue reports whether a caps handshake for indexer is due, recording
// "now" when it is so a burst of concurrent searches fires only one handshake.
func (s *Service) stealthCapsDue(indexer string) bool {
	now := time.Now()
	s.stealthCapsMu.Lock()
	defer s.stealthCapsMu.Unlock()
	if s.stealthCapsAt == nil {
		s.stealthCapsAt = make(map[string]time.Time)
	}
	if last, ok := s.stealthCapsAt[indexer]; ok && now.Sub(last) < stealthCapsInterval {
		return false
	}
	s.stealthCapsAt[indexer] = now
	return true
}

// doStealthCapsHandshake issues the actual t=caps request through the proxy. It
// mirrors fetchTorznab's base-URL normalisation and fail-closed routing: an
// opted-in indexer is never contacted directly, so a routing failure drops the
// handshake silently.
func (s *Service) doStealthCapsHandshake(idx config.IndexerConfig, proxy string) {
	endpoint := strings.TrimSpace(idx.URL)
	if endpoint == "" {
		return
	}
	trimmed := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(strings.ToLower(trimmed), "/api") {
		endpoint = trimmed + "/api"
	} else {
		endpoint = trimmed
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return
	}

	params := url.Values{}
	params.Set("apikey", idx.APIKey)
	params.Set("t", "caps")

	capsURL := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: path.Join(u.Path, "")}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, capsURL.String(), nil)
	if err != nil {
		return
	}
	httpheaders.SetIndexerSearchHeaders(req, idx.UserAgent)
	req.URL.RawQuery = params.Encode()

	if err := stealthproxy.Rewrite(req, proxy); err != nil {
		return
	}

	resp, err := s.httpc.Do(req)
	if err != nil {
		log.Printf("[stealthproxy] caps handshake for %s failed: %v", idx.Name, urlredact.Error(err))
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	log.Printf("[stealthproxy] caps handshake for %s -> %s", idx.Name, resp.Status)
}
