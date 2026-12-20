package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

func floatPtr(v float64) *float64 { return &v }
func boolPtr(v bool) *bool        { return &v }

// Settings represents the application configuration persisted to disk.
type Settings struct {
	Server          ServerSettings          `json:"server"`
	Usenet          []UsenetSettings        `json:"usenet"`
	UsenetEngines   []UsenetEngineSettings  `json:"usenetEngines,omitempty"`
	UsenetPool      UsenetPoolSettings      `json:"usenetPool"`
	Indexers        []IndexerConfig         `json:"indexers"`
	UsenetStealth   UsenetStealthSettings   `json:"usenetStealth"`
	TorrentScrapers []TorrentScraperConfig  `json:"torrentScrapers"`
	Metadata        MetadataSettings        `json:"metadata"`
	Cache           CacheSettings           `json:"cache"`
	WebDAV          WebDAVSettings          `json:"webdav"`
	Database        DatabaseSettings        `json:"database"`
	Streaming       StreamingSettings       `json:"streaming"`
	Import          ImportSettings          `json:"import"`
	SABnzbd         SABnzbdSettings         `json:"sabnzbd"`
	AltMount        *AltMountSettings       `json:"altmount,omitempty"`
	Transmux        TransmuxSettings        `json:"transmux"`
	Playback        PlaybackSettings        `json:"playback"`
	Live            LiveSettings            `json:"live"`
	HomeShelves     HomeShelvesSettings     `json:"homeShelves"`
	Filtering       FilterSettings          `json:"filtering"`
	AnimeFiltering  AnimeFilteringSettings  `json:"animeFiltering"`
	UI              UISettings              `json:"ui"`
	Display         DisplaySettings         `json:"display"`
	Subtitles       SubtitleSettings        `json:"subtitles"`
	MDBList         MDBListSettings         `json:"mdblist"`
	PublicMetaDB    PublicMetaDBSettings    `json:"publicMetaDB,omitempty"`
	Trakt           TraktSettings           `json:"trakt,omitempty"`
	Simkl           SimklSettings           `json:"simkl,omitempty"`
	Scrob           ScrobSettings           `json:"scrob,omitempty"`
	Plex            PlexSettings            `json:"plex,omitempty"`
	Jellyfin        JellyfinSettings        `json:"jellyfin,omitempty"`
	JellyfinBridge  JellyfinBridgeSettings  `json:"jellyfinBridge"`
	Log             LogConfig               `json:"log"`
	ScheduledTasks  ScheduledTasksSettings  `json:"scheduledTasks,omitempty"`
	Network         NetworkSettings         `json:"network,omitempty"`
	Ranking         RankingSettings         `json:"ranking,omitempty"`
	BackupRetention BackupRetentionSettings `json:"backupRetention,omitempty"`
	Sports          SportsSettings          `json:"sports,omitempty"`
	Security        SecuritySettings        `json:"security"`
	// ClientUI holds operator defaults for native-client UI preferences.
	ClientUI ClientUISettings `json:"clientUI"`
	// QualityPresets selects Sonarr/Radarr-compatible quality presets (TRaSH
	// profiles) used instead of the simple ranking settings.
	QualityPresets QualityPresetsSettings `json:"qualityPresets"`
}

// DefaultProfileUnlockTTLHours is the default lifetime of a profile unlock
// token issued by a successful PIN verification.
const DefaultProfileUnlockTTLHours = 12

// SecuritySettings holds server-wide access-control policy.
type SecuritySettings struct {
	// EnforceProfilePins makes the server reject requests that target a
	// PIN-protected profile unless they carry a valid profile unlock token
	// (X-Profile-Unlock header or profileUnlock query parameter). Off by
	// default because older clients do not send unlock tokens.
	EnforceProfilePins bool `json:"enforceProfilePins"`
	// ProfileUnlockTTLHours is the lifetime of an unlock token. 0 means the
	// unlock lasts as long as the account session (including refreshes).
	ProfileUnlockTTLHours int `json:"profileUnlockTtlHours"`
}

// ProfileUnlockTTL returns the unlock lifetime; 0 means session lifetime.
func (s SecuritySettings) ProfileUnlockTTL() time.Duration {
	if s.ProfileUnlockTTLHours <= 0 {
		return 0
	}
	return time.Duration(s.ProfileUnlockTTLHours) * time.Hour
}

// SportsSettings controls which leagues the ESPN-backed sports scoreboard service polls.
// Server-wide (not per-user) since the poller fetches once for the whole server on a
// shared interval - see services/sports.LeagueCatalog for the supported league IDs.
type SportsSettings struct {
	// Nil preserves the enabled default for settings written before this switch existed.
	Enabled *bool `json:"enabled"`
	// No omitempty on these: Normalize() guarantees they're always non-nil ([]/{} at
	// minimum), but Go's encoding/json omits a zero-length slice/map as "empty" regardless
	// of nil-ness when omitempty is set - the common case (no favorites/overrides added
	// yet) would silently drop the field, leaving frontend code like
	// sportsSettings.favoriteTeamIds.includes(...) crashing on undefined instead of
	// working against an empty array.
	EnabledLeagues        []string                     `json:"enabledLeagues"`
	FavoriteTeamIDs       []string                     `json:"favoriteTeamIds"`
	DefaultSourceIDs      []string                     `json:"defaultSourceIds"`
	DefaultCategoryIDs    []string                     `json:"defaultCategoryIds"`
	LeagueSearchOverrides map[string]SportsSearchScope `json:"leagueSearchOverrides"`
}

// SportsSearchScope limits automatic sports stream discovery for one league. Empty lists
// mean every enabled Live TV source/category, matching the global defaults.
type SportsSearchScope struct {
	SourceIDs   []string `json:"sourceIds,omitempty"`
	CategoryIDs []string `json:"categoryIds,omitempty"`
}

// defaultEnabledLeagueIDs is duplicated (not imported) from services/sports.defaultLeagueIDs
// to avoid a config -> services/sports import cycle; keep the two lists in sync.
var defaultEnabledLeagueIDs = []string{"pga", "boxing", "cricket-8048", "nfl", "college-football", "nba", "mens-college-basketball", "womens-college-basketball", "wnba", "mlb", "nhl", "soccer-fifa.world", "soccer-fifa.wwc", "soccer-eng.1", "soccer-eng.2", "soccer-esp.1", "soccer-ger.1", "soccer-ita.1", "soccer-fra.1", "soccer-usa.1", "soccer-usa.nwsl", "soccer-usa.nwsl.cup", "soccer-uefa.champions", "soccer-uefa.europa", "soccer-uefa.europa.conf", "soccer-mex.1", "soccer-ned.1", "soccer-por.1", "ufc", "atp", "wta", "f1", "nascar", "motogp", "indycar", "rugby-180659", "rugby-164205", "rugby-267979", "rugby-242041", "rugby-270559", "rugby-league-3", "aso:tour", "aso:vuelta", "aso:tour-femmes", "aso:paris-nice", "aso:vuelta-femenina", "aso:paris-roubaix", "aso:paris-roubaix-femmes", "aso:liege-bastogne-liege", "aso:liege-bastogne-liege-femmes", "aso:fleche-wallonne", "aso:fleche-wallonne-femmes", "rcs:giro", "cro:cro-race", "uci:road-worlds"}

// Normalize backfills nil fields so every caller of Settings.Sports (not just the sports
// HTTP handlers, which previously did this ad hoc inline) sees a consistent, non-nil shape -
// matching the pattern every other settings struct in this file follows.
func (s *SportsSettings) Normalize() {
	if s.Enabled == nil {
		enabled := true
		s.Enabled = &enabled
	}
	if s.EnabledLeagues == nil {
		s.EnabledLeagues = append([]string(nil), defaultEnabledLeagueIDs...)
	}
	if s.FavoriteTeamIDs == nil {
		s.FavoriteTeamIDs = []string{}
	}
	if s.DefaultSourceIDs == nil {
		s.DefaultSourceIDs = []string{}
	}
	if s.DefaultCategoryIDs == nil {
		s.DefaultCategoryIDs = []string{}
	}
	if s.LeagueSearchOverrides == nil {
		s.LeagueSearchOverrides = map[string]SportsSearchScope{}
	}
}

// PollingLeagueIDs returns the effective server-wide polling selection.
// Normalize a copy so legacy settings receive defaults without changing the caller.
func (s SportsSettings) PollingLeagueIDs() []string {
	s.Normalize()
	if !*s.Enabled {
		return []string{}
	}
	return s.EnabledLeagues
}

type ServerSettings struct {
	Host                       string   `json:"host"`
	Port                       int      `json:"port"`
	BasePath                   string   `json:"basePath,omitempty"`                   // URL path prefix for reverse proxy (e.g. "/mediastorm")
	ExternalBackendURL         string   `json:"externalBackendUrl,omitempty"`         // Public backend URL used for external Watch Together invitations
	HomepageAPIKey             string   `json:"homepageApiKey,omitempty"`             // API key for Homepage dashboard integration
	AllowedPrivateMediaOrigins []string `json:"allowedPrivateMediaOrigins,omitempty"` // Explicit private origins permitted for server-side media requests
	// LANDiscoveryEnabled advertises the server on the local network via
	// mDNS/Bonjour (_mediastorm._tcp). Defaults to true; requires restart.
	LANDiscoveryEnabled bool `json:"lanDiscoveryEnabled"`
	// LANDiscoveryName overrides the advertised instance name (default: hostname).
	LANDiscoveryName string `json:"lanDiscoveryName,omitempty"`
}

// NormalizeExternalBackendURL validates the optional public backend address.
// A trailing /api is accepted because client backend URLs commonly include it;
// Watch Together links target public web routes and therefore store the base
// without that suffix.
func (s *ServerSettings) NormalizeExternalBackendURL() error {
	raw := strings.TrimSpace(s.ExternalBackendURL)
	if raw == "" {
		s.ExternalBackendURL = ""
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || !parsed.IsAbs() {
		return fmt.Errorf("invalid external backend URL %q", raw)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("invalid external backend URL %q: only http and https are permitted", raw)
	}
	if parsed.User != nil {
		return fmt.Errorf("invalid external backend URL %q: credentials are not permitted", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("invalid external backend URL %q: query parameters and fragments are not permitted", raw)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	if strings.HasSuffix(parsed.Path, "/api") {
		parsed.Path = strings.TrimSuffix(parsed.Path, "/api")
	}
	parsed.RawPath = ""
	s.ExternalBackendURL = strings.TrimRight(parsed.String(), "/")
	return nil
}

// NormalizeAllowedPrivateMediaOrigins validates and reduces private media URL
// exceptions to origins so paths, query parameters, and fragments are never
// persisted as part of the outbound-request policy.
func (s *ServerSettings) NormalizeAllowedPrivateMediaOrigins() error {
	seen := make(map[string]struct{}, len(s.AllowedPrivateMediaOrigins))
	normalized := make([]string, 0, len(s.AllowedPrivateMediaOrigins))
	for _, raw := range s.AllowedPrivateMediaOrigins {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("invalid allowed private media origin %q", raw)
		}
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return fmt.Errorf("invalid allowed private media origin %q: only http and https are permitted", raw)
		}
		if parsed.User != nil {
			return fmt.Errorf("invalid allowed private media origin %q: credentials are not permitted", raw)
		}
		hostname := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
		host := hostname
		if strings.Contains(hostname, ":") {
			host = "[" + hostname + "]"
		}
		if port := parsed.Port(); port != "" {
			host += ":" + port
		}
		origin := parsed.Scheme + "://" + host
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		normalized = append(normalized, origin)
	}
	s.AllowedPrivateMediaOrigins = normalized
	return nil
}

type UsenetSettings struct {
	Name        string `json:"name"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	SSL         bool   `json:"ssl"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	Connections int    `json:"connections"`
	Enabled     bool   `json:"enabled"`
	// Backup servers are only asked after the primaries miss or fail.
	Backup          bool     `json:"backup,omitempty"`
	AllowedProfiles []string `json:"allowedProfiles,omitempty"`
}

// UsenetPoolSettings configures how the built-in NNTP pool uses the servers
// in Usenet.
type UsenetPoolSettings struct {
	// LoadMode is "fill" (servers in list order; the next one only takes
	// overflow) or "balanced" (each request to the server expected to
	// deliver soonest, by free connections and recent speed).
	LoadMode string `json:"loadMode"`
}

const (
	UsenetLoadModeFill     = "fill"
	UsenetLoadModeBalanced = "balanced"
)

// UsenetEngineSettings configures an external NZB/WebDAV engine that exposes a
// SABnzbd-compatible control API and a WebDAV file surface.
type UsenetEngineSettings struct {
	Name                string            `json:"name"`
	Type                string            `json:"type"` // altmount | nzbdav | nzbdavex | decypharr | sabnzbd
	Enabled             bool              `json:"enabled"`
	BaseURL             string            `json:"baseUrl"`
	APIPath             string            `json:"apiPath,omitempty"` // defaults to SAB-compatible API path for the selected engine
	APIKey              string            `json:"apiKey,omitempty"`
	Username            string            `json:"username,omitempty"`
	Password            string            `json:"password,omitempty"`
	WebDAVBaseURL       string            `json:"webdavBaseUrl,omitempty"`
	WebDAVUsername      string            `json:"webdavUsername,omitempty"`
	WebDAVPassword      string            `json:"webdavPassword,omitempty"`
	Category            string            `json:"category,omitempty"`
	Priority            string            `json:"priority,omitempty"`
	PollIntervalSeconds int               `json:"pollIntervalSeconds,omitempty"`
	TimeoutSeconds      int               `json:"timeoutSeconds,omitempty"`
	Config              map[string]string `json:"config,omitempty"`
	AllowedProfiles     []string          `json:"allowedProfiles,omitempty"`
}

func normalizeEnabledUsenetEngines(engines []UsenetEngineSettings) []UsenetEngineSettings {
	enabledSeen := false
	for i := range engines {
		if !engines[i].Enabled {
			continue
		}
		if enabledSeen {
			engines[i].Enabled = false
			continue
		}
		enabledSeen = true
	}
	return engines
}

type IndexerConfig struct {
	Name            string   `json:"name"`
	URL             string   `json:"url"`
	APIKey          string   `json:"apiKey"`
	Type            string   `json:"type"`       // newznab | torznab
	Categories      string   `json:"categories"` // Comma-separated newznab category IDs (e.g., "2000,2010,2020" for movies, "5000,5010,5020" for TV)
	Enabled         bool     `json:"enabled"`
	AllowedProfiles []string `json:"allowedProfiles,omitempty"`
	// UserAgent overrides the User-Agent sent for searches and NZB downloads.
	// Some indexers reject requests unless they come from a recent *arr tool.
	UserAgent string `json:"userAgent,omitempty"`
	// StealthProxy opts this indexer into stealth routing: its searches and NZB
	// downloads go through the stealth proxy so they present that proxy's client
	// profile (e.g. Prowlarr/Radarr) instead of mediastorm's. This is the master
	// switch — enabling it on any indexer makes mediastorm run the built-in proxy
	// (UsenetStealth.ProxyURL overrides the endpoint). Routing is fail-closed: an
	// opted-in indexer whose request cannot be proxied fails rather than
	// connecting directly.
	StealthProxy bool `json:"stealthProxy,omitempty"`
	// StealthMovieIDSearch (only honoured when StealthProxy is set) searches
	// movies by Newznab id (t=movie&imdbid=…) like Radarr instead of a free-text
	// title query, so the indexer sees an *arr-style request. A free-text query
	// still runs in parallel as a fallback, so indexers without movie-search keep
	// working.
	StealthMovieIDSearch bool `json:"stealthMovieIdSearch,omitempty"`
	// StealthAutoCategories (only honoured when StealthProxy is set, and only when
	// no Categories are configured above) scopes searches to the indexer's
	// top-level categories for the media type like Radarr/Sonarr, instead of an
	// uncategorised search. The categories come from the indexer's caps (so
	// localised parents such as 5100 "TV - DE" are included, which the standard
	// parent does not cover); until those are known, or when the indexer lists
	// none, the standard Newznab parent (movies 2000 / TV 5000) is used. Needs
	// the caps handshake below, which runs for this toggle even when that one
	// is off.
	StealthAutoCategories bool `json:"stealthAutoCategories,omitempty"`
	// StealthCapsHandshake (only honoured when StealthProxy is set) performs an
	// occasional Newznab t=caps handshake through the proxy, like a real Prowlarr
	// that fetches an indexer's capabilities. mediastorm historically never issued
	// caps, which was a residual tell. Throttled to one handshake per indexer per
	// interval; best-effort and never fails a search (a search with
	// auto-categories waits briefly for the indexer's first caps).
	StealthCapsHandshake bool `json:"stealthCapsHandshake,omitempty"`
}

// StealthMovieIDSearchEnabled reports whether movie id-search (t=movie&imdbid)
// should be used for this indexer: it requires stealth routing plus the
// per-indexer toggle.
func (c IndexerConfig) StealthMovieIDSearchEnabled() bool {
	return c.StealthProxy && c.StealthMovieIDSearch
}

// StealthAutoCategoriesEnabled reports whether a default Newznab category should
// be sent for this indexer when none is configured: it requires stealth routing
// plus the per-indexer toggle.
func (c IndexerConfig) StealthAutoCategoriesEnabled() bool {
	return c.StealthProxy && c.StealthAutoCategories
}

// StealthCapsHandshakeEnabled reports whether a periodic t=caps handshake should
// run for this indexer: it requires stealth routing plus the per-indexer toggle.
func (c IndexerConfig) StealthCapsHandshakeEnabled() bool {
	return c.StealthProxy && c.StealthCapsHandshake
}

// UsenetStealthSettings configures the stealth proxy that opted-in usenet
// indexer traffic is routed through so it presents a different client
// fingerprint (TLS/HTTP/headers). Per-indexer opt-in is IndexerConfig.StealthProxy.
type UsenetStealthSettings struct {
	// ProxyURL optionally overrides the stealth-proxy endpoint. Leave empty to
	// use the built-in, mediastorm-managed proxy on loopback
	// (stealthproxy.DefaultEndpoint, e.g. http://127.0.0.1:8191). Set it to a
	// remote URL to route through your own external proxy instead, in which case
	// mediastorm does not run a local proxy process.
	ProxyURL string `json:"proxyUrl,omitempty"`
	// ProwlarrUserAgent overrides the User-Agent the built-in managed proxy sends
	// on search/caps requests (its Prowlarr identity). Leave empty for the sensible
	// default (DefaultProwlarrUserAgent). To follow a newer Prowlarr release, change
	// only the version and keep the "(alpine 3.24.x)" OS: the proxy's TLS handshake is
	// the Alpine images' OpenSSL 3.5 one, which another OS (e.g. a native Ubuntu
	// install on OpenSSL 3.0) would contradict. Applies only to the managed
	// proxy, not to a remote ProxyURL (that proxy carries its own identity). A change
	// takes effect when the proxy next (re)starts; mediastorm restarts it automatically.
	ProwlarrUserAgent string `json:"prowlarrUserAgent,omitempty"`
	// RadarrUserAgent overrides the User-Agent the built-in managed proxy sends on
	// NZB grabs (its Radarr identity). Same rules as ProwlarrUserAgent; empty uses
	// DefaultRadarrUserAgent.
	RadarrUserAgent string `json:"radarrUserAgent,omitempty"`
}

// Default client identities the built-in managed stealth proxy presents when no
// per-install override is set: a current LinuxServer.io Prowlarr (search/caps)
// and Radarr (NZB grab) as those images report themselves (checked on both
// images). The OS part must fit the TLS fingerprint: the LinuxServer.io images
// are Alpine with OpenSSL 3.5.x, the OpenSSL the proxy loads, while a native
// Ubuntu 24.04 install runs OpenSSL 3.0, a different TLS stack (key-share
// groups at least; its JA4 was not captured). Keep these in step with upstream
// *arr releases; the same strings are mirrored in the fpproxy standalone
// fallback (backend/tools/stealthproxy/Program.cs) and the admin-UI
// placeholders.
const (
	DefaultProwlarrUserAgent = "Prowlarr/3.1.0.5799 (alpine 3.24.4)"
	DefaultRadarrUserAgent   = "Radarr/7.0.3.10918 (alpine 3.24.4)"
)

// EffectiveProwlarrUserAgent is the Prowlarr identity the managed proxy should
// present: the configured override when set, otherwise DefaultProwlarrUserAgent.
func (u UsenetStealthSettings) EffectiveProwlarrUserAgent() string {
	if v := strings.TrimSpace(u.ProwlarrUserAgent); v != "" {
		return v
	}
	return DefaultProwlarrUserAgent
}

// EffectiveRadarrUserAgent is the Radarr identity the managed proxy should
// present: the configured override when set, otherwise DefaultRadarrUserAgent.
func (u UsenetStealthSettings) EffectiveRadarrUserAgent() string {
	if v := strings.TrimSpace(u.RadarrUserAgent); v != "" {
		return v
	}
	return DefaultRadarrUserAgent
}

// ErrNoChange can be returned from an Update callback to skip the save
// without reporting an error (the callback found nothing to change).
var ErrNoChange = errors.New("config: no change")
