package indexer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/stealthproxy"
)

type capsHit struct {
	query    url.Values
	upstream string
}

// capsProxyService wires a stealth indexer named "Test" whose proxy URL points
// at a test server standing in for the proxy. It returns the service and a
// channel that receives each request the fake proxy sees.
func capsProxyService(t *testing.T, caps bool) (*Service, chan capsHit) {
	t.Helper()
	hits := make(chan capsHit, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- capsHit{query: r.URL.Query(), upstream: r.Header.Get(stealthproxy.UpstreamHeader)}
		fmt.Fprint(w, `<caps></caps>`)
	}))
	t.Cleanup(proxy.Close)

	settings := config.DefaultSettings()
	settings.UsenetStealth.ProxyURL = proxy.URL
	settings.Indexers = []config.IndexerConfig{{
		Name:                 "Test",
		URL:                  "https://indexer.example",
		APIKey:               "secret",
		Type:                 "newznab",
		Enabled:              true,
		StealthProxy:         true,
		StealthCapsHandshake: caps,
	}}
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(settings); err != nil {
		t.Fatal(err)
	}
	return NewService(mgr, nil, nil), hits
}

func waitCaps(t *testing.T, hits chan capsHit) capsHit {
	t.Helper()
	select {
	case h := <-hits:
		return h
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for caps handshake")
		return capsHit{}
	}
}

func TestStealthCapsHandshakeFires(t *testing.T) {
	svc, hits := capsProxyService(t, true)
	svc.maybeStealthCapsHandshake(indexerByName(t, svc, "Test"))

	h := waitCaps(t, hits)
	if got := h.query.Get("t"); got != "caps" {
		t.Fatalf("t = %q, want caps", got)
	}
	if got := h.query.Get("apikey"); got != "secret" {
		t.Fatalf("apikey = %q, want secret", got)
	}
	if h.upstream != "https://indexer.example" {
		t.Fatalf("X-FP-Upstream = %q, want https://indexer.example", h.upstream)
	}
}

func TestStealthCapsHandshakeThrottled(t *testing.T) {
	svc, hits := capsProxyService(t, true)
	idx := indexerByName(t, svc, "Test")
	svc.maybeStealthCapsHandshake(idx)
	waitCaps(t, hits) // first one fires

	// A second call within the interval must not fire again.
	svc.maybeStealthCapsHandshake(idx)
	select {
	case <-hits:
		t.Fatal("caps handshake fired twice within the throttle interval")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestStealthCapsHandshakeDisabled(t *testing.T) {
	svc, hits := capsProxyService(t, false) // caps toggle off
	svc.maybeStealthCapsHandshake(indexerByName(t, svc, "Test"))
	select {
	case <-hits:
		t.Fatal("caps handshake fired while disabled")
	case <-time.After(300 * time.Millisecond):
	}
}

// indexerByName pulls the registered indexer from settings so tests exercise the
// same struct the search path passes to the handshake.
func indexerByName(t *testing.T, s *Service, name string) config.IndexerConfig {
	t.Helper()
	settings, err := s.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, idx := range settings.Indexers {
		if idx.Name == name {
			return idx
		}
	}
	t.Fatalf("indexer %q not found", name)
	return config.IndexerConfig{}
}
