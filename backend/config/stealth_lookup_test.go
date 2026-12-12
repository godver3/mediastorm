package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestStealthAllowedHosts(t *testing.T) {
	s := Settings{Indexers: []IndexerConfig{
		{Name: "a", URL: "https://API.Geek.example/", StealthProxy: true},
		{Name: "b", URL: "https://other.example", StealthProxy: false},
		{Name: "c", URL: "ninja.example/api", StealthProxy: true},
		{Name: "d", URL: "https://api.geek.example/x", StealthProxy: true},
	}}
	got := s.StealthAllowedHosts()
	want := []string{"geek.example", "ninja.example"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

// A settings file that fails to load (e.g. mid-write) must not turn an
// opted-in indexer's grab into a direct connection: the last good settings win.
func TestManagerStealthProxyForIndexerFailClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	m := NewManager(path)
	s := DefaultSettings()
	s.Indexers = []IndexerConfig{{Name: "Geek", URL: "https://geek.example", StealthProxy: true}, {Name: "Plain", URL: "https://plain.example"}}
	if err := m.Save(s); err != nil {
		t.Fatal(err)
	}
	if got := m.StealthProxyForIndexer("Geek"); got == "" {
		t.Fatal("opted-in indexer should resolve a proxy")
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Load(); err == nil {
		t.Skip("corrupt settings unexpectedly loaded")
	}
	if got := m.StealthProxyForIndexer("Geek"); got == "" {
		t.Fatal("load failure must fall back to last good settings, not route directly")
	}
	if got := m.StealthProxyForIndexer("Plain"); got != "" {
		t.Fatalf("non-opted-in indexer must stay direct, got %q", got)
	}
}

func TestStealthDefaultsOff(t *testing.T) {
	s := DefaultSettings()
	if s.StealthProxyEnabled() || s.ManageBuiltInStealthProxy() {
		t.Fatal("stealth proxy must be off by default")
	}
}

// NZB links often come from another host of the indexer's domain than its
// API, so the registrable domain is allowed; IP addresses and single labels
// stay as they are.
func TestStealthAllowedHostsUseRegistrableDomain(t *testing.T) {
	s := Settings{Indexers: []IndexerConfig{
		{Name: "a", URL: "https://treasure-maps.com", StealthProxy: true},
		{Name: "b", URL: "https://api.indexer.co.uk/api", StealthProxy: true},
		{Name: "c", URL: "http://192.168.1.20:9117", StealthProxy: true},
		{Name: "d", URL: "http://prowlarr:9696", StealthProxy: true},
	}}
	got := s.StealthAllowedHosts()
	want := []string{"treasure-maps.com", "indexer.co.uk", "192.168.1.20", "prowlarr"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}
