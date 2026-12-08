package config

import (
	"encoding/json"
	"testing"

	"novastream/internal/stealthproxy"
)

func TestStealthProxyForIndexer(t *testing.T) {
	s := Settings{
		UsenetStealth: UsenetStealthSettings{ProxyURL: "http://127.0.0.1:8191"},
		Indexers: []IndexerConfig{
			{Name: "Routed", StealthProxy: true},
			{Name: "Direct", StealthProxy: false},
		},
	}
	if got := s.StealthProxyForIndexer("Routed"); got != "http://127.0.0.1:8191" {
		t.Fatalf("Routed => %q", got)
	}
	if got := s.StealthProxyForIndexer("routed"); got != "http://127.0.0.1:8191" {
		t.Fatalf("case-insensitive match failed => %q", got)
	}
	if got := s.StealthProxyForIndexer("Direct"); got != "" {
		t.Fatalf("Direct opted out but got %q", got)
	}
	if got := s.StealthProxyForIndexer("Unknown"); got != "" {
		t.Fatalf("Unknown => %q", got)
	}
	if got := s.StealthProxyForIndexer(""); got != "" {
		t.Fatalf("empty name => %q", got)
	}
}

// Kill switch: an opted-in indexer with no explicit ProxyURL must still route
// (to the built-in managed endpoint), never fall back to a direct connection.
func TestStealthProxyOptedInWithoutURLUsesManagedEndpoint(t *testing.T) {
	s := Settings{Indexers: []IndexerConfig{{Name: "Routed", StealthProxy: true}}}
	want := stealthproxy.DefaultEndpoint()
	if got := s.StealthProxyForIndexer("Routed"); got != want {
		t.Fatalf("opted-in without URL must use managed endpoint %q, got %q", want, got)
	}
	// A non-opted-in indexer still routes nowhere.
	if got := s.StealthProxyForIndexer("Routed2"); got != "" {
		t.Fatalf("unknown indexer => %q", got)
	}
}

func TestEffectiveStealthProxyURL(t *testing.T) {
	if got := (Settings{}).EffectiveStealthProxyURL(); got != stealthproxy.DefaultEndpoint() {
		t.Fatalf("empty => %q, want default", got)
	}
	s := Settings{UsenetStealth: UsenetStealthSettings{ProxyURL: "http://proxy.example:9000"}}
	if got := s.EffectiveStealthProxyURL(); got != "http://proxy.example:9000" {
		t.Fatalf("override => %q", got)
	}
}

func TestStealthProxyEnabledAndManaged(t *testing.T) {
	off := Settings{Indexers: []IndexerConfig{{Name: "A"}}}
	if off.StealthProxyEnabled() {
		t.Fatal("no opt-in should be disabled")
	}
	if off.ManageBuiltInStealthProxy() {
		t.Fatal("disabled must not manage a proxy")
	}
	local := Settings{Indexers: []IndexerConfig{{Name: "A", StealthProxy: true}}}
	if !local.StealthProxyEnabled() || !local.ManageBuiltInStealthProxy() {
		t.Fatal("opted-in + loopback endpoint should manage the built-in proxy")
	}
	remote := Settings{
		UsenetStealth: UsenetStealthSettings{ProxyURL: "http://proxy.example:9000"},
		Indexers:      []IndexerConfig{{Name: "A", StealthProxy: true}},
	}
	if !remote.StealthProxyEnabled() {
		t.Fatal("opted-in should be enabled")
	}
	if remote.ManageBuiltInStealthProxy() {
		t.Fatal("a remote proxy URL must not spawn a local process")
	}
}

func TestUsenetStealthJSONRoundTrip(t *testing.T) {
	in := Settings{
		UsenetStealth: UsenetStealthSettings{
			ProxyURL:          "http://proxy:8191",
			ProwlarrUserAgent: "Prowlarr/9.9 (alpine)",
			RadarrUserAgent:   "Radarr/9.9 (alpine)",
		},
		Indexers: []IndexerConfig{{
			Name:                  "A",
			StealthProxy:          true,
			StealthMovieIDSearch:  true,
			StealthAutoCategories: true,
			StealthCapsHandshake:  true,
		}},
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Settings
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.UsenetStealth.ProxyURL != "http://proxy:8191" {
		t.Fatalf("proxyUrl lost: %q", out.UsenetStealth.ProxyURL)
	}
	if out.UsenetStealth.ProwlarrUserAgent != "Prowlarr/9.9 (alpine)" {
		t.Fatalf("prowlarrUserAgent lost: %q", out.UsenetStealth.ProwlarrUserAgent)
	}
	if out.UsenetStealth.RadarrUserAgent != "Radarr/9.9 (alpine)" {
		t.Fatalf("radarrUserAgent lost: %q", out.UsenetStealth.RadarrUserAgent)
	}
	if len(out.Indexers) != 1 {
		t.Fatalf("indexer lost: %+v", out.Indexers)
	}
	got := out.Indexers[0]
	if !got.StealthProxy || !got.StealthMovieIDSearch || !got.StealthAutoCategories || !got.StealthCapsHandshake {
		t.Fatalf("per-indexer stealth flags lost: %+v", got)
	}
	if !got.StealthMovieIDSearchEnabled() || !got.StealthAutoCategoriesEnabled() || !got.StealthCapsHandshakeEnabled() {
		t.Fatalf("stealth enabled-helpers disagree: %+v", got)
	}
}

func TestEffectiveUserAgents(t *testing.T) {
	// No override: fall back to the sensible built-in identities.
	empty := UsenetStealthSettings{}
	if got := empty.EffectiveProwlarrUserAgent(); got != DefaultProwlarrUserAgent {
		t.Fatalf("empty prowlarr UA => %q, want %q", got, DefaultProwlarrUserAgent)
	}
	if got := empty.EffectiveRadarrUserAgent(); got != DefaultRadarrUserAgent {
		t.Fatalf("empty radarr UA => %q, want %q", got, DefaultRadarrUserAgent)
	}

	// Whitespace-only override is treated as unset.
	ws := UsenetStealthSettings{ProwlarrUserAgent: "   ", RadarrUserAgent: "\t "}
	if ws.EffectiveProwlarrUserAgent() != DefaultProwlarrUserAgent || ws.EffectiveRadarrUserAgent() != DefaultRadarrUserAgent {
		t.Fatal("whitespace-only override should fall back to the default")
	}

	// An explicit override wins.
	set := UsenetStealthSettings{ProwlarrUserAgent: "Prowlarr/9.9 (x)", RadarrUserAgent: "Radarr/9.9 (x)"}
	if got := set.EffectiveProwlarrUserAgent(); got != "Prowlarr/9.9 (x)" {
		t.Fatalf("override prowlarr => %q", got)
	}
	if got := set.EffectiveRadarrUserAgent(); got != "Radarr/9.9 (x)" {
		t.Fatalf("override radarr => %q", got)
	}
}
