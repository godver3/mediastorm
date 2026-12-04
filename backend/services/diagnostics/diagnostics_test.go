package diagnostics

import (
	"testing"

	"novastream/config"
)

func ids(r Report) map[string]Severity {
	out := map[string]Severity{}
	for _, i := range r.Issues {
		out[i.ID] = i.Severity
	}
	return out
}

func baseSettings(mode config.StreamingServiceMode) config.Settings {
	var s config.Settings
	s.Streaming.ServiceMode = mode
	s.Metadata.TMDBAPIKey = "k"
	return s
}

func withIndexer(s *config.Settings) {
	s.Indexers = append(s.Indexers, config.IndexerConfig{Name: "geek", Type: "newznab", Enabled: true})
}
func withEngine(s *config.Settings) {
	s.UsenetEngines = append(s.UsenetEngines, config.UsenetEngineSettings{Name: "oracle", Type: "mediastorm", Enabled: true, BaseURL: "http://x"})
}
func withScraper(s *config.Settings, typ string) {
	s.TorrentScrapers = append(s.TorrentScrapers, config.TorrentScraperConfig{Name: typ, Type: typ, Enabled: true})
}
func withDebrid(s *config.Settings) {
	s.Streaming.DebridProviders = append(s.Streaming.DebridProviders, config.DebridProviderSettings{Name: "RD", Enabled: true, APIKey: "k"})
}

var oneProfile = []Profile{{ID: "p1", Name: "Liam"}}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name    string
		in      func() Input
		want    map[string]Severity
		notWant []string
	}{
		{
			// The live instance: hybrid, no NNTP servers, an external engine,
			// debrid + scrapers. Must produce no blockers.
			name: "hybrid with engine and no NNTP is healthy",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeHybrid)
				s.Metadata.TVDBAPIKey = "k"
				s.Usenet = []config.UsenetSettings{{Name: "Eweka", Enabled: false}}
				withIndexer(&s)
				withEngine(&s)
				withScraper(&s, "torrentio")
				withScraper(&s, "stremio-direct")
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{},
		},
		{
			name: "hybrid needs only one path",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeHybrid)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{},
		},
		{
			name: "usenet indexer without provider or engine blocks",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeUsenet)
				withIndexer(&s)
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{"no-content-path": SeverityBlocker},
		},
		{
			name: "local libraries soften a missing content path",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeUsenet)
				return Input{Settings: s, Profiles: oneProfile, LocalLibraries: 1}
			},
			want: map[string]Severity{"no-content-path": SeverityWarning},
		},
		{
			name: "debrid mode with only a direct scraper works but warns",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				withScraper(&s, "internetarchive")
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{"debrid-direct-only": SeverityWarning},
		},
		{
			name: "empty mode is usenet-only, so debrid sources are unused",
			in: func() Input {
				s := baseSettings("")
				withIndexer(&s)
				withEngine(&s)
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{"unused-debrid-sources": SeverityInfo},
		},
		{
			name: "torznab indexers unused in debrid mode",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				s.Indexers = []config.IndexerConfig{{Name: "jackett", Type: "torznab", Enabled: true}}
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{"unused-usenet-sources": SeverityInfo},
		},
		{
			name: "no metadata keys blocks; TVDB only warns",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				s.Metadata.TMDBAPIKey = ""
				withScraper(&s, "torrentio")
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{"metadata-missing": SeverityBlocker},
		},
		{
			name: "TVDB only warns",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				s.Metadata.TMDBAPIKey = ""
				s.Metadata.TVDBAPIKey = "k"
				withScraper(&s, "torrentio")
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile}
			},
			want: map[string]Severity{"metadata-no-tmdb": SeverityWarning},
		},
		{
			name: "profile restricted out of every source",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				s.Streaming.DebridProviders[0].AllowedProfiles = []string{"p1"}
				return Input{Settings: s, Profiles: []Profile{{ID: "p1", Name: "A"}, {ID: "p2", Name: "B"}}}
			},
			want: map[string]Severity{"profile-no-sources": SeverityBlocker},
		},
		{
			name: "all debrid failing is a blocker only when it is the sole path",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile, Debrid: []DebridAccount{{Name: "RD", Error: "401"}}}
			},
			want: map[string]Severity{"debrid-error-rd": SeverityWarning, "debrid-all-failing": SeverityBlocker},
		},
		{
			name: "failing debrid with a working usenet path only warns",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeHybrid)
				withIndexer(&s)
				withEngine(&s)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile, Debrid: []DebridAccount{{Name: "RD", Error: "401"}}}
			},
			want:    map[string]Severity{"debrid-error-rd": SeverityWarning},
			notWant: []string{"debrid-all-failing"},
		},
		{
			name: "expiring premium warns, lifetime does not",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				return Input{Settings: s, Profiles: oneProfile, Debrid: []DebridAccount{
					{Name: "RD", PremiumActive: true, HasExpiry: true, DaysRemaining: 3},
					{Name: "TB", PremiumActive: true, IsLifetime: true, HasExpiry: true, DaysRemaining: 1},
				}}
			},
			want: map[string]Severity{"debrid-expiring-rd": SeverityWarning},
		},
		{
			name: "kids content list with no lists, no profiles, default password",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				return Input{Settings: s, DefaultPassword: true, Profiles: []Profile{{ID: "k", Name: "Kid", IsKids: true, KidsMode: "content_list"}}}
			},
			want: map[string]Severity{"kids-empty-list-k": SeverityBlocker, "default-password": SeverityWarning},
		},
		{
			name: "all shelves disabled warns",
			in: func() Input {
				s := baseSettings(config.StreamingServiceModeDebrid)
				withScraper(&s, "torrentio")
				withDebrid(&s)
				s.HomeShelves.Shelves = []config.ShelfConfig{{ID: "a", Enabled: false}}
				return Input{Settings: s}
			},
			want: map[string]Severity{"home-empty": SeverityWarning, "no-profiles": SeverityBlocker},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := Evaluate(tc.in())
			got := ids(r)
			if len(got) != len(tc.want) {
				t.Fatalf("issues = %v, want %v", got, tc.want)
			}
			for id, sev := range tc.want {
				if got[id] != sev {
					t.Errorf("issue %q = %q, want %q (all: %v)", id, got[id], sev, got)
				}
			}
			for _, id := range tc.notWant {
				if _, ok := got[id]; ok {
					t.Errorf("unexpected issue %q", id)
				}
			}
			if len(r.Issues) > 0 && r.Blockers > 0 && r.Issues[0].Severity != SeverityBlocker {
				t.Errorf("blockers must sort first: %v", r.Issues)
			}
		})
	}
}

func TestUsableSearch(t *testing.T) {
	// Hybrid, usenet streams via an engine but no indexer: the torrent
	// scraper cannot count because nothing can stream its results.
	s := baseSettings(config.StreamingServiceModeHybrid)
	withEngine(&s)
	withScraper(&s, "torrentio")
	if PathsFor(s, "").UsableSearch() {
		t.Fatal("scraper without a debrid path must not count as usable search")
	}
	withIndexer(&s)
	if !PathsFor(s, "").UsableSearch() {
		t.Fatal("indexer + engine should be usable search")
	}
	// Nothing streams yet: fall back to any configured search source.
	n := baseSettings(config.StreamingServiceModeHybrid)
	withScraper(&n, "torrentio")
	if !PathsFor(n, "").UsableSearch() {
		t.Fatal("with no streaming path, configured scrapers still count")
	}
}
