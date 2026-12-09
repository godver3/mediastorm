package config

import (
	"net/url"
	"strings"
)

// StealthProxyForIndexer resolves the stealth-proxy endpoint for the named
// indexer from the current settings. Unlike Settings.StealthProxyForIndexer it
// stays fail-closed when the settings file cannot be read (for example while it
// is mid-write): it falls back to the last settings that loaded successfully, so
// an opted-in indexer is never contacted directly just because a Load failed.
func (m *Manager) StealthProxyForIndexer(indexer string) string {
	if m == nil {
		return ""
	}
	settings, err := m.Load()
	m.stealthMu.Lock()
	defer m.stealthMu.Unlock()
	if err == nil {
		m.stealthLastGood = &settings
		return settings.StealthProxyForIndexer(indexer)
	}
	if m.stealthLastGood != nil {
		return m.stealthLastGood.StealthProxyForIndexer(indexer)
	}
	return ""
}

// StealthAllowedHosts lists the hostnames of the indexers opted into stealth
// routing. The managed proxy forwards only to these hosts, so it cannot be used
// as a general-purpose forwarder.
func (s Settings) StealthAllowedHosts() []string {
	seen := map[string]bool{}
	var hosts []string
	for _, idx := range s.Indexers {
		if !idx.StealthProxy {
			continue
		}
		raw := strings.TrimSpace(idx.URL)
		if raw != "" && !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		h := strings.ToLower(u.Hostname())
		if h != "" && !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	return hosts
}
