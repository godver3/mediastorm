package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"novastream/internal/stealthproxy"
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
	// no Categories are configured above) scopes searches to the standard Newznab
	// parent category for the media type (movies 2000 / TV 5000) like
	// Radarr/Sonarr, instead of an uncategorised search.
	StealthAutoCategories bool `json:"stealthAutoCategories,omitempty"`
	// StealthCapsHandshake (only honoured when StealthProxy is set) performs an
	// occasional Newznab t=caps handshake through the proxy, like a real Prowlarr
	// that fetches an indexer's capabilities. mediastorm historically never issued
	// caps, which was a residual tell. Throttled to one handshake per indexer per
	// interval; best-effort and never blocks or fails a search.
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

// IndexerUserAgent returns the User-Agent override configured for the named
// indexer, or "" when none is set.
func (s Settings) IndexerUserAgent(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	for _, idx := range s.Indexers {
		if strings.EqualFold(strings.TrimSpace(idx.Name), name) {
			return strings.TrimSpace(idx.UserAgent)
		}
	}
	return ""
}

// StealthProxyForIndexer returns the stealth proxy endpoint to route the named
// indexer's usenet traffic through, or "" when the indexer did not opt in (or is
// unknown). An opted-in indexer always yields a non-empty endpoint — the
// configured ProxyURL, else the built-in managed endpoint — so routing never
// falls back to a direct connection (the kill switch is enforced at the call
// sites, which fail when this endpoint cannot be used).
func (s Settings) StealthProxyForIndexer(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	for _, idx := range s.Indexers {
		if strings.EqualFold(strings.TrimSpace(idx.Name), name) {
			if idx.StealthProxy {
				return s.EffectiveStealthProxyURL()
			}
			return ""
		}
	}
	return ""
}

// EffectiveStealthProxyURL is the stealth-proxy endpoint in effect: the
// configured ProxyURL when set, otherwise the built-in managed endpoint.
func (s Settings) EffectiveStealthProxyURL() string {
	if u := strings.TrimSpace(s.UsenetStealth.ProxyURL); u != "" {
		return u
	}
	return stealthproxy.DefaultEndpoint()
}

// StealthProxyEnabled reports whether any indexer opted into stealth routing.
// This is the master switch mediastorm uses to decide whether to run the
// built-in proxy process.
func (s Settings) StealthProxyEnabled() bool {
	for _, idx := range s.Indexers {
		if idx.StealthProxy {
			return true
		}
	}
	return false
}

// ManageBuiltInStealthProxy reports whether mediastorm should run its own proxy
// process: the feature is enabled and the effective endpoint is loopback (a
// remote ProxyURL means the operator runs their own proxy).
func (s Settings) ManageBuiltInStealthProxy() bool {
	return s.StealthProxyEnabled() && stealthproxy.IsLoopback(s.EffectiveStealthProxyURL())
}

type TorrentScraperConfig struct {
	Name              string            `json:"name"`    // "Torrentio", "Prowlarr", "Jackett", "Zilean", "AIOStreams", "PenguPlay", "Nyaa", "Comet", "MediaFusion", "Internet Archive"
	Type              string            `json:"type"`    // "torrentio", "prowlarr", "jackett", "zilean", "aiostreams", "stremio-direct", "nyaa", "comet", "mediafusion", "internetarchive"
	URL               string            `json:"url"`     // For Prowlarr/Jackett/Zilean/Stremio addons/Nyaa/Internet Archive (full URL with config token if needed)
	APIKey            string            `json:"apiKey"`  // For Prowlarr/Jackett
	Options           string            `json:"options"` // For Torrentio: URL path options (e.g., "sort=qualitysize|qualityfilter=480p,scr,cam")
	Enabled           bool              `json:"enabled"`
	SkipNameFiltering bool              `json:"skipNameFiltering"` // Trust this source instead of inferring media identity from release names.
	Config            map[string]string `json:"config,omitempty"`  // Scraper-specific config
	AllowedProfiles   []string          `json:"allowedProfiles,omitempty"`
}

type MetadataSettings struct {
	TVDBAPIKey       string   `json:"tvdbApiKey"`
	TMDBAPIKey       string   `json:"tmdbApiKey"`
	AIProvider       string   `json:"aiProvider,omitempty"`
	AIAPIKey         string   `json:"aiApiKey,omitempty"`
	AIModel          string   `json:"aiModel,omitempty"`
	AIBaseURL        string   `json:"aiBaseUrl,omitempty"`
	GeminiAPIKey     string   `json:"geminiApiKey,omitempty"`
	Language         []string `json:"language"`
	PrimaryLanguage  string   `json:"primaryLanguage"`
	AllowAdultSearch bool     `json:"allowAdultSearch"`
}

func normalizeMetadataLanguages(languages []string) []string {
	seen := make(map[string]bool, len(languages))
	out := make([]string, 0, len(languages))
	for _, lang := range languages {
		lang = strings.TrimSpace(lang)
		if lang == "" {
			continue
		}
		key := strings.ToLower(lang)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, lang)
	}
	if len(out) == 0 {
		return []string{"eng"}
	}
	return out
}

// EffectivePrimaryLanguage returns the configured primary metadata language.
func (m MetadataSettings) EffectivePrimaryLanguage() string {
	languages := normalizeMetadataLanguages(m.Language)
	primary := strings.TrimSpace(m.PrimaryLanguage)
	if primary == "" {
		return languages[0]
	}
	for _, lang := range languages {
		if strings.EqualFold(lang, primary) {
			return lang
		}
	}
	return languages[0]
}

func (m *MetadataSettings) NormalizeLanguages() {
	m.Language = normalizeMetadataLanguages(m.Language)
	primary := strings.TrimSpace(m.PrimaryLanguage)
	if primary == "" {
		m.PrimaryLanguage = m.Language[0]
		return
	}
	for _, lang := range m.Language {
		if strings.EqualFold(lang, primary) {
			m.PrimaryLanguage = lang
			return
		}
	}
	m.PrimaryLanguage = m.Language[0]
}

func normalizeAIProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "none":
		return ""
	case "ollama":
		return "ollama"
	case "gemini", "google", "google-gemini":
		return "gemini"
	case "openai", "chatgpt", "gpt":
		return "openai"
	case "anthropic", "claude":
		return "anthropic"
	case "openrouter", "open-router":
		return "openrouter"
	case "nanogpt", "nano-gpt", "nano_gpt":
		return "nanogpt"
	case "linkapi", "link-api", "link_api":
		return "linkapi"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

// NormalizeAISettings keeps the newer provider-agnostic AI settings and the
// legacy geminiApiKey field in sync for older saved configs and clients.
func (m *MetadataSettings) NormalizeAISettings() {
	m.AIProvider = normalizeAIProvider(m.AIProvider)
	if m.AIProvider == "" && strings.TrimSpace(m.AIAPIKey) == "" && strings.TrimSpace(m.GeminiAPIKey) != "" {
		m.AIProvider = "gemini"
		m.AIAPIKey = m.GeminiAPIKey
	}
	if strings.TrimSpace(m.AIProvider) == "" && strings.TrimSpace(m.AIAPIKey) != "" {
		m.AIProvider = "gemini"
	}
	if m.AIProvider == "gemini" && strings.TrimSpace(m.AIAPIKey) != "" {
		m.GeminiAPIKey = m.AIAPIKey
	}
}

type CacheSettings struct {
	Directory        string `json:"directory"`
	MetadataTTLHours int    `json:"metadataTtlHours"`
}

// LogConfig represents logging configuration (for altmount compatibility)
type LogConfig struct {
	File       string `json:"file"`
	Level      string `json:"level"`
	MaxSize    int    `json:"maxSize"`
	MaxAge     int    `json:"maxAge"`
	MaxBackups int    `json:"maxBackups"`
	Compress   bool   `json:"compress"`
}

// TranscodingSwitch is one of the Jellyfin bridge's "Disable … Transcoding"
// choices: inherit (the server-wide setting, the default), on (transcoding
// disabled for Jellyfin apps) or off (allowed for them, also when the
// server-wide setting disables it). The switch was a boolean before, so it is
// always stored as one (on is true, inherit and off false); off is recorded in
// a separate allow… key (see JellyfinBridgeSettings.MarshalJSON). Settings
// saved by older versions read as before, and an older version still loads
// these settings (it reads off as inherit).
type TranscodingSwitch string

const (
	TranscodingInherit TranscodingSwitch = "inherit"
	TranscodingOn      TranscodingSwitch = "on"
	TranscodingOff     TranscodingSwitch = "off"
)

// UnmarshalJSON reads a switch, or the boolean of older settings.
func (s *TranscodingSwitch) UnmarshalJSON(data []byte) error {
	var old bool
	if json.Unmarshal(data, &old) == nil {
		*s = TranscodingInherit
		if old {
			*s = TranscodingOn
		}
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*s = TranscodingSwitch(strings.ToLower(strings.TrimSpace(value))).normalized()
	return nil
}

// MarshalJSON writes on as true and inherit and off as false; off is kept by
// the allow… keys JellyfinBridgeSettings writes next to it.
func (s TranscodingSwitch) MarshalJSON() ([]byte, error) {
	if s.normalized() == TranscodingOn {
		return []byte("true"), nil
	}
	return []byte("false"), nil
}

type jellyfinBridgeSettingsJSON JellyfinBridgeSettings

// MarshalJSON stores an off transcoding switch as allowVideoTranscoding /
// allowAudioTranscoding, so the switches themselves stay booleans that older
// versions can decode.
func (s JellyfinBridgeSettings) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		jellyfinBridgeSettingsJSON
		AllowVideoTranscoding bool `json:"allowVideoTranscoding,omitempty"`
		AllowAudioTranscoding bool `json:"allowAudioTranscoding,omitempty"`
		// For older versions, which read only the boolean.
		AutoAvoidVideoTranscoding bool `json:"autoAvoidVideoTranscoding"`
	}{
		jellyfinBridgeSettingsJSON(s),
		s.DisableVideoTranscoding.normalized() == TranscodingOff,
		s.DisableAudioTranscoding.normalized() == TranscodingOff,
		s.AvoidVideoTranscoding.normalized() != PreferenceOff,
	})
}

// UnmarshalJSON reads the allow… keys back into an off switch. A switch
// that is on wins, and "off" given as the switch itself (the admin form)
// is read as off too.
func (s *JellyfinBridgeSettings) UnmarshalJSON(data []byte) error {
	aux := struct {
		*jellyfinBridgeSettingsJSON
		AllowVideoTranscoding     bool              `json:"allowVideoTranscoding"`
		AllowAudioTranscoding     bool              `json:"allowAudioTranscoding"`
		AvoidVideoTranscoding     *PreferenceSwitch `json:"avoidVideoTranscoding"`
		AutoAvoidVideoTranscoding *bool             `json:"autoAvoidVideoTranscoding"`
	}{jellyfinBridgeSettingsJSON: (*jellyfinBridgeSettingsJSON)(s)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	// avoidVideoTranscoding replaced the autoAvoidVideoTranscoding boolean:
	// true inherits the server-wide setting, false is off.
	switch {
	case aux.AvoidVideoTranscoding != nil:
		s.AvoidVideoTranscoding = aux.AvoidVideoTranscoding.normalized()
	case aux.AutoAvoidVideoTranscoding != nil && !*aux.AutoAvoidVideoTranscoding:
		s.AvoidVideoTranscoding = PreferenceOff
	case aux.AutoAvoidVideoTranscoding != nil:
		s.AvoidVideoTranscoding = PreferenceInherit
	}
	if aux.AllowVideoTranscoding && s.DisableVideoTranscoding.normalized() != TranscodingOn {
		s.DisableVideoTranscoding = TranscodingOff
	}
	if aux.AllowAudioTranscoding && s.DisableAudioTranscoding.normalized() != TranscodingOn {
		s.DisableAudioTranscoding = TranscodingOff
	}
	return nil
}

func (s TranscodingSwitch) normalized() TranscodingSwitch {
	switch s {
	case TranscodingOn, TranscodingOff:
		return s
	}
	return TranscodingInherit
}

// Disabled tells whether transcoding is disabled, given the server-wide setting.
func (s TranscodingSwitch) Disabled(server bool) bool {
	switch s.normalized() {
	case TranscodingOn:
		return true
	case TranscodingOff:
		return false
	}
	return server
}

// VideoCopyOnly and AudioCopyOnly tell whether Jellyfin apps get their video
// or audio copied only: the bridge's own switch, or the server-wide one it
// inherits.
func (s JellyfinBridgeSettings) VideoCopyOnly() bool {
	return s.DisableVideoTranscoding.Disabled(s.ServerVideoCopy)
}

func (s JellyfinBridgeSettings) AudioCopyOnly() bool {
	return s.DisableAudioTranscoding.Disabled(s.ServerAudioCopy)
}

// AvoidsVideoTranscoding tells whether the automatic version avoids video
// transcoding for Jellyfin apps: the bridge's own switch, or the
// server-wide setting it inherits.
func (s JellyfinBridgeSettings) AvoidsVideoTranscoding() bool {
	return s.AvoidVideoTranscoding.Enabled(s.ServerAvoidVideoTranscoding)
}

// PreferenceSwitch is a client-specific setting that inherits the
// server-wide one, or is turned on or off. Stored as its name; a boolean
// (an older setting) reads as on or off.
type PreferenceSwitch string

const (
	PreferenceInherit PreferenceSwitch = "inherit"
	PreferenceOn      PreferenceSwitch = "on"
	PreferenceOff     PreferenceSwitch = "off"
)

func (s PreferenceSwitch) normalized() PreferenceSwitch {
	switch s {
	case PreferenceOn, PreferenceOff:
		return s
	}
	return PreferenceInherit
}

// Enabled tells whether the setting is on, given the server-wide one.
func (s PreferenceSwitch) Enabled(server bool) bool {
	switch s.normalized() {
	case PreferenceOn:
		return true
	case PreferenceOff:
		return false
	}
	return server
}

func (s *PreferenceSwitch) UnmarshalJSON(data []byte) error {
	var old bool
	if json.Unmarshal(data, &old) == nil {
		*s = PreferenceOff
		if old {
			*s = PreferenceOn
		}
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*s = PreferenceSwitch(strings.ToLower(strings.TrimSpace(value))).normalized()
	return nil
}

func (s PreferenceSwitch) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(s.normalized()))
}

// TransmuxSettings describes optional container conversion for browser playback
type TransmuxSettings struct {
	Enabled          bool   `json:"enabled"`
	FFmpegPath       string `json:"ffmpegPath"`
	FFprobePath      string `json:"ffprobePath"`
	HLSTempDirectory string `json:"hlsTempDirectory"` // Directory for HLS segment storage (default: /tmp/novastream-hls)
	// HardwareAcceleration controls GPU-accelerated H.264 encoding (and HDR/DV
	// tone mapping) for web transcodes. One of: "auto" (probe and pick the best
	// working encoder), "none" (force CPU libx264), or an explicit backend
	// ("nvenc", "qsv", "vaapi", "videotoolbox"). Empty is treated as "auto".
	// For Docker deployments the relevant device must be passed through
	// (e.g. --device /dev/dri for VAAPI/QSV, or the NVIDIA container runtime).
	HardwareAcceleration string `json:"hardwareAcceleration,omitempty"`
	// DisableVideoTranscoding never re-encodes video for playback, for any
	// client: it is copied whatever the client can decode, and a session that
	// needs an encode (Cast, a DLNA H.264 profile) does not play. Live TV keeps
	// the channel's video (browsers still get AAC audio). The Jellyfin bridge's
	// own switch of the same name applies on top for its apps.
	DisableVideoTranscoding bool `json:"disableVideoTranscoding"`
	// DisableAudioTranscoding never converts audio for playback: every track is
	// copied as it is, whatever the client can decode. Exceptions: Cast keeps
	// its AAC, Blu-ray/DVD PCM is converted in HLS (no segment format holds it),
	// and Live TV with a timeshift window keeps its uniform stereo AAC (a
	// channel's audio changes between programmes, and one playlist must not
	// change codec). The Jellyfin bridge's own switch of the same name applies
	// on top for its apps.
	DisableAudioTranscoding bool `json:"disableAudioTranscoding"`
	// AvoidVideoTranscoding prefers, for every player, the best-ranked release
	// whose video the client plays as it is over one that would need its video
	// transcoded; when none fits, the best one is transcoded. (With video
	// transcoding disabled, releases the client cannot play are always
	// skipped.) The Jellyfin bridge inherits it unless set there.
	AvoidVideoTranscoding bool `json:"avoidVideoTranscoding"`
}

var validHardwareAccelerationValues = map[string]struct{}{
	"auto":         {},
	"none":         {},
	"nvenc":        {},
	"qsv":          {},
	"vaapi":        {},
	"videotoolbox": {},
}

// NormalizeHardwareAcceleration validates and normalizes the server-wide web
// transcode encoder preference. An empty value preserves backwards
// compatibility and is persisted as "auto" once settings are next saved.
func (s *TransmuxSettings) NormalizeHardwareAcceleration() error {
	value := strings.ToLower(strings.TrimSpace(s.HardwareAcceleration))
	if value == "" {
		value = "auto"
	}
	if _, ok := validHardwareAccelerationValues[value]; !ok {
		return fmt.Errorf("hardware acceleration must be one of auto, none, nvenc, qsv, vaapi, or videotoolbox")
	}
	s.HardwareAcceleration = value
	return nil
}

// WebDAVSettings defines WebDAV server configuration
type WebDAVSettings struct {
	Enabled  bool   `json:"enabled"`
	Prefix   string `json:"prefix"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// DatabaseSettings defines database configuration for queue management
type DatabaseSettings struct {
	Path                   string `json:"path"`                             // SQLite queue.db path (legacy, will be retired)
	URL                    string `json:"url,omitempty"`                    // PostgreSQL connection URL (e.g. postgres://user:pass@host:5432/db?sslmode=disable)
	MaxOpenConns           int    `json:"maxOpenConns,omitempty"`           // Max open connections in pool (default 25)
	MaxIdleConns           int    `json:"maxIdleConns,omitempty"`           // Min idle connections in pool (default 5)
	ConnMaxLifetimeMinutes int    `json:"connMaxLifetimeMinutes,omitempty"` // Max connection lifetime in minutes (default 30)
}

// StreamingSettings defines streaming and download configuration
type StreamingSettings struct {
	MaxDownloadWorkers         int                      `json:"maxDownloadWorkers"`
	MaxCacheSizeMB             int                      `json:"maxCacheSizeMB"`
	ServiceMode                StreamingServiceMode     `json:"serviceMode"`
	ResolveFirstReadySource    bool                     `json:"resolveFirstReadySource"` // Resolve candidates from the first completed search source before all sources finish
	SearchMode                 SearchMode               `json:"searchMode"`              // Reserved search aggregation policy; currently not consumed by search execution
	DebridProviders            []DebridProviderSettings `json:"debridProviders,omitempty"`
	UsenetResolutionTimeoutSec int                      `json:"usenetResolutionTimeoutSec"` // Timeout for usenet content resolution in seconds (0 = no limit)
	UsenetPreflightProbeSec    int                      `json:"usenetPreflightProbeSec"`    // Per-candidate pre-download availability probe budget in seconds (default: 5, 0 = default)
	// ResolutionSettleWindowMs gives already-running, better-ranked candidates a
	// bounded grace period after another candidate validates. Zero disables the
	// grace period, so the first valid candidate wins immediately when
	// ResolutionEndRaceEarly is enabled. Positive values wait up to this many
	// milliseconds for a better-ranked in-flight candidate. The setting is
	// ignored when ResolutionEndRaceEarly is disabled because that mode always
	// waits for every concurrent candidate to finish.
	ResolutionSettleWindowMs int `json:"resolutionSettleWindowMs"`
	// ResolutionEndRaceEarly, when true, adopts the first valid candidate unless
	// ResolutionSettleWindowMs gives an already-running, better-ranked candidate
	// a bounded grace period. When false, the race waits for every
	// concurrent candidate, ignores the settle window, and selects the
	// best-ranked valid result. This setting only applies when
	// ResolveFirstReadySource is enabled.
	ResolutionEndRaceEarly    bool    `json:"resolutionEndRaceEarly"`
	IndexerTimeoutSec         float64 `json:"indexerTimeoutSec"`         // Timeout for indexer/scraper searches in seconds (default: 5)
	HealthCheckTimeoutSec     int     `json:"healthCheckTimeoutSec"`     // Timeout for manual debrid/usenet health checks in seconds (default: 15)
	MaxAlternateTitleSearches int     `json:"maxAlternateTitleSearches"` // Max alternate/international titles to search per item (capped at 3; 0 means the cap)
	MaxDailyUsenetQueries     int     `json:"maxDailyUsenetQueries"`     // Max query attempts per indexer for daily episodes (default: 5)
	// NZBDownloadBudget limits NZB downloads per catalog title across all
	// indexers and profiles (see internal/nzbfetch). Global, off by default.
	NZBDownloadBudget bool `json:"nzbDownloadBudget"`
}

// SearchMode determines how scraper/indexer results are aggregated
type SearchMode string

const (
	// SearchModeFast is the legacy label for early-return aggregation.
	SearchModeFast SearchMode = "fast"
	// SearchModeAccurate is the legacy label for complete aggregation.
	// Search execution does not currently branch on SearchMode.
	SearchModeAccurate SearchMode = "accurate"
)

type StreamingServicePriority string

const (
	StreamingServicePriorityNone   StreamingServicePriority = "none"
	StreamingServicePriorityUsenet StreamingServicePriority = "usenet"
	StreamingServicePriorityDebrid StreamingServicePriority = "debrid"
)

type StreamingServiceMode string

const (
	StreamingServiceModeUsenet StreamingServiceMode = "usenet"
	StreamingServiceModeDebrid StreamingServiceMode = "debrid"
	StreamingServiceModeHybrid StreamingServiceMode = "hybrid"
)

type DebridProviderSettings struct {
	Name            string            `json:"name"`
	Provider        string            `json:"provider"`
	APIKey          string            `json:"apiKey"`
	Enabled         bool              `json:"enabled"`
	Config          map[string]string `json:"config,omitempty"` // Provider-specific settings (e.g., "autoClearQueue": "true" for Torbox)
	AllowedProfiles []string          `json:"allowedProfiles,omitempty"`
	// ProxyEnabled routes every request for this provider (API calls, link
	// unrestricts, stream downloads, probes) through ProxyURL. It is all or
	// nothing: there is no split between API and download traffic.
	ProxyEnabled bool `json:"proxyEnabled,omitempty"`
	// ProxyURL is an http://, https://, socks5:// or socks5h:// proxy URL,
	// optionally with user:pass credentials.
	ProxyURL string `json:"proxyUrl,omitempty"`
}

// EffectiveProxyURL returns the proxy this provider must use, or "" when the
// proxy is off. An enabled proxy with no URL is an error rather than a silent
// direct connection, so callers fail closed instead of leaking the server IP.
func (p DebridProviderSettings) EffectiveProxyURL() (string, error) {
	if !p.ProxyEnabled {
		return "", nil
	}
	proxyURL := strings.TrimSpace(p.ProxyURL)
	if proxyURL == "" {
		return "", fmt.Errorf("debrid provider %q has its proxy enabled but no proxy URL set", p.Name)
	}
	return proxyURL, nil
}

// ImportSettings defines import/queue processing configuration
type ImportSettings struct {
	QueueProcessingIntervalSeconds int  `json:"queueProcessingIntervalSeconds"`
	RarMaxWorkers                  int  `json:"rarMaxWorkers"`
	RarMaxCacheSizeMB              int  `json:"rarMaxCacheSizeMb"`
	RarEnableMemoryPreload         bool `json:"rarEnableMemoryPreload"`
	RarMaxMemoryGB                 int  `json:"rarMaxMemoryGB"`
	VerifyPar2Completeness         bool `json:"verifyPar2Completeness"` // Reject structurally-incomplete releases via the PAR2 recovery-set manifest before RAR indexing
	// UsenetMaxConcurrentFileParsers is the hard cap on how many NZB file
	// parsers may fetch yEnc headers in parallel for a single title. It bounds
	// the number of NNTP header round-trips a single resolve can issue, even
	// when the pool has many free connections.
	UsenetMaxConcurrentFileParsers int `json:"usenetMaxConcurrentFileParsers"`
	// UsenetParserShareDivisor spreads the resolve's header fetches across a
	// fraction of the pool's currently-free connections (1/N) so that several
	// concurrent requests can each parallelize without one starving them. 0 or 1
	// disables the sharing heuristic and uses the hard cap directly.
	UsenetParserShareDivisor int `json:"usenetParserShareDivisor"`
}

// SABnzbdSettings defines SABnzbd fallback configuration
type SABnzbdSettings struct {
	Enabled        *bool  `json:"enabled"`
	FallbackHost   string `json:"fallbackHost"`
	FallbackAPIKey string `json:"fallbackApiKey"`
}

// AltMountSettings captures legacy AltMount configuration and is ignored by the
// current server. The struct is retained to gracefully load older configs.
type AltMountSettings struct {
	BaseURL string `json:"baseUrl"`
	APIKey  string `json:"apiKey"`
}

// PlaybackSettings controls how the client should launch resolved streams.
type PlaybackSettings struct {
	PreferredPlayer               string                    `json:"preferredPlayer"`
	PreferredAudioLanguage        string                    `json:"preferredAudioLanguage,omitempty"`
	PreferredSubtitleLanguage     string                    `json:"preferredSubtitleLanguage,omitempty"`
	AllowedTrackLanguages         []string                  `json:"allowedTrackLanguages,omitempty"`
	PreferredSubtitleMode         string                    `json:"preferredSubtitleMode,omitempty"`
	PauseWhenAppInactive          bool                      `json:"pauseWhenAppInactive"` // Pause playback when the app becomes inactive or backgrounded
	UseLoadingScreen              bool                      `json:"useLoadingScreen,omitempty"`
	SubtitleSize                  float64                   `json:"subtitleSize,omitempty"`              // Scaling factor for subtitle size (1.0 = default)
	SubtitleUseCropDetectPosition bool                      `json:"subtitleUseCropDetectPosition"`       // Use detected video letterbox bars for subtitle placement
	SubtitleColor                 string                    `json:"subtitleColor,omitempty"`             // Text color as #RRGGBB
	SubtitleOpacity               float64                   `json:"subtitleOpacity,omitempty"`           // Text opacity (0.0-1.0)
	SubtitleFont                  string                    `json:"subtitleFont,omitempty"`              // SRT/VTT subtitle font family
	SubtitleBold                  bool                      `json:"subtitleBold,omitempty"`              // Render SRT/VTT subtitle text in bold
	SubtitleOutlineEnabled        bool                      `json:"subtitleOutlineEnabled"`              // Show text outline around subtitles
	SubtitleOutlineColor          string                    `json:"subtitleOutlineColor"`                // Outline color as #RRGGBB
	SubtitleOutlineWeight         float64                   `json:"subtitleOutlineWeight"`               // Outline weight (0.0-1.0)
	SubtitleBackgroundEnabled     bool                      `json:"subtitleBackgroundEnabled"`           // Show subtitle background box
	SubtitleBackgroundColor       string                    `json:"subtitleBackgroundColor"`             // Background color as #RRGGBB
	SubtitleBackgroundOpacity     float64                   `json:"subtitleBackgroundOpacity"`           // Background opacity (0.0-1.0)
	SeekForwardSeconds            int                       `json:"seekForwardSeconds"`                  // Seconds to skip forward (default 30)
	SeekBackwardSeconds           int                       `json:"seekBackwardSeconds"`                 // Seconds to skip backward (default 10)
	ForceAACTranscoding           bool                      `json:"forceAacTranscoding"`                 // Force transcoding of AC3/EAC3/DTS audio to AAC for Bluetooth compatibility
	AutoPlayTrailersTV            bool                      `json:"autoPlayTrailersTV,omitempty"`        // Auto-play trailers in backdrop on TV details pages
	RewindOnResumeFromPause       int                       `json:"rewindOnResumeFromPause"`             // Seconds to rewind when unpausing (default 0)
	RewindOnPlaybackStart         int                       `json:"rewindOnPlaybackStart"`               // Seconds to rewind when resuming from saved progress (default 0)
	DisablePrequeue               bool                      `json:"disablePrequeue"`                     // Disable automatic prequeue on page load (streams only resolve when Play is pressed)
	PrerollMode                   string                    `json:"prerollMode,omitempty"`               // disabled, artwork, default, or custom
	PrerollAssetID                string                    `json:"prerollAssetId,omitempty"`            // Content hash used when prerollMode is custom
	PrerollMediaScope             string                    `json:"prerollMediaScope,omitempty"`         // all, movies, or tv
	PrerollSkipIfPrequeueReady    bool                      `json:"prerollSkipIfPrequeueReady"`          // Skip pre-roll when a prepared stream is already ready
	StreamMigrationEnabled        bool                      `json:"streamMigrationEnabled"`              // Switch to the next ranked stream when native playback cannot sustain the current stream
	IgnoreDVCompatibilityCheck    bool                      `json:"ignoreDolbyVisionCompatibilityCheck"` // Skip Android display DV capability check before playback
	CreditsDetectionEnabled       bool                      `json:"creditsDetectionEnabled"`             // Enable on-device credits detection/OCR during playback
	CreditsAutoSkip               bool                      `json:"creditsAutoSkip"`                     // Automatically play the next episode after credits are detected
	CreditsDetection              bool                      `json:"creditsDetection"`                    // Legacy name for creditsAutoSkip
	MatchFrameRate                bool                      `json:"matchFrameRate"`                      // Request TV display refresh rate matching during playback
	LiveClosedCaptionExtraction   bool                      `json:"liveClosedCaptionExtraction"`         // Extract EIA-608 closed captions from live TV (server-side, default on)
	ScrobbleStartDelaySeconds     int                       `json:"scrobbleStartDelaySeconds"`           // Active playback time before real-time scrobble events begin (0 = immediately)
	WatchlistAutoRemoveMovies     string                    `json:"watchlistAutoRemoveMovies,omitempty"` // off (default), watched, or started: drop movies from the watchlist automatically
	WatchlistAutoRemoveShows      string                    `json:"watchlistAutoRemoveShows,omitempty"`  // off (default), watched (all aired non-special episodes), or started
	MaxConcurrentStreams          int                       `json:"maxConcurrentStreams"`                // Global max concurrent VOD streams across all accounts (0 = unlimited)
	MaxResultsPerResolution       int                       `json:"maxResultsPerResolution"`             // Maximum number of results per resolution tier (0 = no limit)
	YouTubeProxyURL               string                    `json:"youtubeProxyUrl,omitempty"`           // Optional proxy URL passed to yt-dlp for YouTube extraction/downloads
	Thumbnails                    PlaybackThumbnailSettings `json:"thumbnails"`                          // Seek-preview thumbnail generation settings
}

type PlaybackThumbnailSettings struct {
	SeekrEnabled bool   `json:"seekrEnabled"`
	SeekrAPIKey  string `json:"seekrApiKey,omitempty"`
	Enabled      bool   `json:"enabled"`
	Workers      int    `json:"workers"`
}

func (p *PlaybackSettings) NormalizeAllowedTrackLanguages() {
	seen := make(map[string]struct{}, len(p.AllowedTrackLanguages))
	cleaned := make([]string, 0, len(p.AllowedTrackLanguages))
	for _, raw := range p.AllowedTrackLanguages {
		code := strings.ToLower(strings.TrimSpace(strings.Trim(raw, "'\"")))
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		cleaned = append(cleaned, code)
	}
	if len(cleaned) == 0 {
		p.AllowedTrackLanguages = nil
		return
	}
	p.AllowedTrackLanguages = cleaned
}

func (p *PlaybackSettings) NormalizePreroll() {
	p.PrerollMode = strings.ToLower(strings.TrimSpace(p.PrerollMode))
	switch p.PrerollMode {
	case "artwork", "default":
		p.PrerollAssetID = ""
	case "custom":
		p.PrerollAssetID = strings.ToLower(strings.TrimSpace(p.PrerollAssetID))
	default:
		p.PrerollMode = "disabled"
		p.PrerollAssetID = ""
	}
	p.PrerollMediaScope = strings.ToLower(strings.TrimSpace(p.PrerollMediaScope))
	switch p.PrerollMediaScope {
	case "movies", "tv":
	default:
		p.PrerollMediaScope = "all"
	}
}

// LiveTVFilterSettings controls backend-side filtering for Live TV channels.
type LiveTVFilterSettings struct {
	EnabledCategories []string `json:"enabledCategories"` // Only show channels in these categories (empty = show all)
	MaxChannels       int      `json:"maxChannels"`       // Overall channel limit (0 = no limit)
}

func (f *LiveTVFilterSettings) UnmarshalJSON(data []byte) error {
	type alias LiveTVFilterSettings
	var raw struct {
		EnabledCategories interface{} `json:"enabledCategories"`
		MaxChannels       int         `json:"maxChannels"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	f.MaxChannels = raw.MaxChannels
	switch v := raw.EnabledCategories.(type) {
	case nil:
		f.EnabledCategories = nil
	case []interface{}:
		f.EnabledCategories = make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				f.EnabledCategories = append(f.EnabledCategories, s)
			}
		}
	case string:
		if strings.TrimSpace(v) == "" {
			f.EnabledCategories = nil
		} else {
			f.EnabledCategories = []string{v}
		}
	default:
		var decoded alias
		if err := json.Unmarshal(data, &decoded); err != nil {
			return err
		}
		*f = LiveTVFilterSettings(decoded)
	}
	return nil
}

// LivePlaylistSource represents a named M3U playlist source.
type LivePlaylistSource struct {
	AllowedAccounts         *[]string            `json:"allowedAccounts,omitempty"` // Nil retains legacy visibility unless account assignment is required
	ID                      string               `json:"id"`
	Name                    string               `json:"name"`
	Mode                    string               `json:"mode,omitempty"`
	PlaylistURL             string               `json:"playlistUrl"`
	HDHomeRunHost           string               `json:"hdhomerunHost,omitempty"`
	HDHomeRunGuideEmail     string               `json:"hdhomerunGuideEmail,omitempty"`
	HDHomeRunGuideDeviceIDs string               `json:"hdhomerunGuideDeviceIds,omitempty"`
	ManifestURL             string               `json:"manifestUrl,omitempty"` // Stremio addon manifest URL (used when mode is "stremio")
	ProxyURL                string               `json:"proxyUrl"`
	XtreamHost              string               `json:"xtreamHost,omitempty"`
	XtreamUsername          string               `json:"xtreamUsername,omitempty"`
	XtreamPassword          string               `json:"xtreamPassword,omitempty"`
	StalkerPortalURL        string               `json:"stalkerPortalUrl,omitempty"`
	StalkerMAC              string               `json:"stalkerMac,omitempty"`
	StalkerSerialNumber     string               `json:"stalkerSerialNumber,omitempty"`
	StalkerDeviceID         string               `json:"stalkerDeviceId,omitempty"`
	StalkerDeviceID2        string               `json:"stalkerDeviceId2,omitempty"`
	StalkerSignature        string               `json:"stalkerSignature,omitempty"`
	StalkerModel            string               `json:"stalkerModel,omitempty"`
	MaxStreams              int                  `json:"maxStreams,omitempty"`
	PlaylistCacheTTLHours   int                  `json:"playlistCacheTtlHours,omitempty"`
	ProbeSizeMB             int                  `json:"probeSizeMb,omitempty"`
	AnalyzeDurationSec      int                  `json:"analyzeDurationSec,omitempty"`
	LowLatency              bool                 `json:"lowLatency,omitempty"`
	StreamFormat            string               `json:"streamFormat,omitempty"`
	Filtering               LiveTVFilterSettings `json:"filtering,omitempty"`
	EPG                     EPGSettings          `json:"epg,omitempty"`
	Enabled                 *bool                `json:"enabled,omitempty"`
	AllowedProfiles         []string             `json:"allowedProfiles,omitempty"`
}

// EPGSource represents a single EPG data source.
type EPGSource struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // "xmltv"
	URL      string `json:"url"`
	Priority int    `json:"priority"` // Lower = higher priority
	Enabled  bool   `json:"enabled"`
}

// EPGSettings controls Electronic Program Guide configuration.
type EPGSettings struct {
	Enabled              bool        `json:"enabled"`
	XmltvUrl             string      `json:"xmltvUrl,omitempty"` // Simple XMLTV URL (alternative to Sources array)
	Sources              []EPGSource `json:"sources,omitempty"`
	RefreshIntervalHours int         `json:"refreshIntervalHours"` // Default: 12
	RetentionDays        int         `json:"retentionDays"`        // Default: 7
	TimeOffsetMinutes    int         `json:"timeOffsetMinutes"`    // Shift EPG program times by this many minutes (positive = forward, negative = backward)
}

// LiveSettings controls Live TV playlist caching behavior.
type LiveSettings struct {
	RequireAccountAssignment bool                 `json:"requireAccountAssignment"`
	AllowedAccounts          *[]string            `json:"allowedAccounts,omitempty"` // Access to a legacy single-source connection
	Mode                     string               `json:"mode"`                      // "m3u", "hdhomerun", "xtream", "stremio", or "stalker"
	PlaylistURL              string               `json:"playlistUrl"`               // M3U playlist URL (used when mode is "m3u")
	HDHomeRunHost            string               `json:"hdhomerunHost,omitempty"`
	HDHomeRunGuideEmail      string               `json:"hdhomerunGuideEmail,omitempty"`
	HDHomeRunGuideDeviceIDs  string               `json:"hdhomerunGuideDeviceIds,omitempty"`
	ManifestURL              string               `json:"manifestUrl,omitempty"`
	ProxyURL                 string               `json:"proxyUrl,omitempty"`
	Sources                  []LivePlaylistSource `json:"sources,omitempty"`
	PlaylistSources          []LivePlaylistSource `json:"playlistSources,omitempty"`
	XtreamHost               string               `json:"xtreamHost"`     // Xtream Codes server URL (e.g., "http://example.com:8080")
	XtreamUsername           string               `json:"xtreamUsername"` // Xtream Codes username
	XtreamPassword           string               `json:"xtreamPassword"` // Xtream Codes password
	StalkerPortalURL         string               `json:"stalkerPortalUrl,omitempty"`
	StalkerMAC               string               `json:"stalkerMac,omitempty"`
	StalkerSerialNumber      string               `json:"stalkerSerialNumber,omitempty"`
	StalkerDeviceID          string               `json:"stalkerDeviceId,omitempty"`
	StalkerDeviceID2         string               `json:"stalkerDeviceId2,omitempty"`
	StalkerSignature         string               `json:"stalkerSignature,omitempty"`
	StalkerModel             string               `json:"stalkerModel,omitempty"`
	MaxStreams               int                  `json:"maxStreams"` // Maximum concurrent Live TV streams per provider (0 = unlimited)
	PlaylistCacheTTLHours    int                  `json:"playlistCacheTtlHours"`
	ProbeSizeMB              int                  `json:"probeSizeMb"`        // FFmpeg probesize in MB (0 = default ~5MB)
	AnalyzeDurationSec       int                  `json:"analyzeDurationSec"` // FFmpeg analyzeduration in seconds (0 = default ~5s)
	LowLatency               bool                 `json:"lowLatency"`         // Enable low-latency mode (nobuffer + low_delay flags)
	StreamFormat             string               `json:"streamFormat"`       // "hls" (default) or "direct" - how to deliver live streams to clients
	// TimeshiftMinutes is how far back an Android TV client can pause or rewind a live channel,
	// kept as HLS segments on this server (0 = off, the default). See LiveSettings.TimeshiftWindow.
	TimeshiftMinutes int                  `json:"timeshiftMinutes"`
	Filtering        LiveTVFilterSettings `json:"filtering"` // Backend-side channel filtering
	EPG              EPGSettings          `json:"epg"`       // Electronic Program Guide settings
	// Comskip finds commercial breaks in finished recordings (off by default).
	Comskip ComskipSettings `json:"comskip"`
}

// ComskipSettings runs comskip (https://github.com/erikkaashoek/Comskip) on
// finished recordings and keeps its commercial breaks as an EDL file next to
// the recording, which the Jellyfin bridge offers as skippable segments.
// Off by default; switching it off also stops offering the breaks.
type ComskipSettings struct {
	Enabled bool   `json:"enabled"`
	Path    string `json:"path,omitempty"`    // comskip binary (default "comskip" on PATH)
	IniPath string `json:"iniPath,omitempty"` // comskip.ini to use (default: EDL output only)
}

// MaxLiveTimeshiftMinutes bounds the window: the server keeps every segment inside it on disk.
const MaxLiveTimeshiftMinutes = 240

// TimeshiftWindow is the server-side live pause / rewind window, 0 when timeshift is off.
func (ls *LiveSettings) TimeshiftWindow() time.Duration {
	if ls.TimeshiftMinutes <= 0 {
		return 0
	}
	return time.Duration(min(ls.TimeshiftMinutes, MaxLiveTimeshiftMinutes)) * time.Minute
}

// GetEffectivePlaylistURL returns the playlist URL based on the configured mode.
// For Xtream Codes mode, it constructs the M3U URL from the credentials.
func (ls *LiveSettings) GetEffectivePlaylistURL() string {
	if strings.EqualFold(strings.TrimSpace(ls.Mode), "hdhomerun") {
		lineup, _ := HDHomeRunURL(ls.HDHomeRunHost, "/lineup.m3u")
		return lineup
	}
	if ls.Mode == "xtream" && ls.XtreamHost != "" && ls.XtreamUsername != "" && ls.XtreamPassword != "" {
		host := strings.TrimRight(ls.XtreamHost, "/")
		return fmt.Sprintf("%s/get.php?username=%s&password=%s&type=m3u&output=ts",
			host, url.QueryEscape(ls.XtreamUsername), url.QueryEscape(ls.XtreamPassword))
	}
	return ls.PlaylistURL
}

// ShelfConfig represents a configurable home screen shelf.
type ShelfConfig struct {
	ID                     string                 `json:"id"`                          // Unique identifier (e.g., "continue-watching", "watchlist", "trending-movies")
	Name                   string                 `json:"name"`                        // Display name
	Enabled                bool                   `json:"enabled"`                     // Whether the shelf is visible
	Order                  int                    `json:"order"`                       // Sort order (lower numbers appear first)
	Type                   string                 `json:"type,omitempty"`              // "builtin" (default), "mdblist", "stremio", "tmdb", "trakt", "simkl", "letterboxd", "genre", "decade", "collection-hub", or "library"
	LibraryID              string                 `json:"libraryId,omitempty"`         // Configured media library selected by a "library" shelf
	ListURL                string                 `json:"listUrl,omitempty"`           // MDBList URL for custom lists (e.g., https://mdblist.com/lists/username/list-name/json)
	AddonManifestURL       string                 `json:"addonManifestUrl,omitempty"`  // Stremio add-on manifest URL selected by a "stremio" shelf
	AddonCatalogType       string                 `json:"addonCatalogType,omitempty"`  // Stremio catalog media type ("movie" or "series")
	AddonCatalogID         string                 `json:"addonCatalogId,omitempty"`    // Stremio catalog ID from the add-on manifest
	AddonName              string                 `json:"addonName,omitempty"`         // Stremio add-on name captured during manifest ingestion
	TMDBSourceType         string                 `json:"tmdbSourceType,omitempty"`    // TMDB source builder type (public-list, production-company, network, movie-collection, person-credits, director-credits, custom-discover)
	TMDBSourceID           string                 `json:"tmdbSourceId,omitempty"`      // Numeric TMDB list/company/network/collection/person ID
	TMDBSourceName         string                 `json:"tmdbSourceName,omitempty"`    // Resolved source name shown by the shelf editor
	TMDBMediaType          string                 `json:"tmdbMediaType,omitempty"`     // "movie", "tv", or "all"
	TMDBDiscoverQuery      string                 `json:"tmdbDiscoverQuery,omitempty"` // URL-encoded custom filters shared by every TMDB source type
	StreamingServices      []StreamingServiceLink `json:"streamingServices,omitempty"` // Service cards for the built-in Streaming Services shelf
	CollectionItems        []CollectionHubLink    `json:"collectionItems,omitempty"`   // Shelf cards for collection hub shelves
	TraktAccountID         string                 `json:"traktAccountId,omitempty"`    // Trakt account ID, or "__all__" for master-account global watchlists
	TraktListType          string                 `json:"traktListType,omitempty"`     // "watchlist" or "custom"
	TraktListID            string                 `json:"traktListId,omitempty"`       // Trakt custom list slug/ID when traktListType == "custom"
	PublicMetaDBAccountID  string                 `json:"publicMetaDBAccountId,omitempty"`
	PublicMetaDBListID     string                 `json:"publicMetaDBListId,omitempty"`
	SimklAccountID         string                 `json:"simklAccountId,omitempty"`         // Simkl account ID
	SimklListType          string                 `json:"simklListType,omitempty"`          // Simkl status bucket: "plantowatch", "watching", "completed", "hold", or "dropped"
	SimklMediaType         string                 `json:"simklMediaType,omitempty"`         // Simkl media bucket: "movies", "shows", or "anime"
	LetterboxdListID       string                 `json:"letterboxdListId,omitempty"`       // MDBList external-list ID for an imported Letterboxd list
	LetterboxdListURL      string                 `json:"letterboxdListUrl,omitempty"`      // Public Letterboxd list URL
	Limit                  int                    `json:"limit,omitempty"`                  // Optional limit on number of items returned (0 = no limit)
	ActivityWindowDays     int                    `json:"activityWindowDays,omitempty"`     // Shared-activity lookback window for backend activity shelves
	MinimumProfiles        int                    `json:"minimumProfiles,omitempty"`        // Minimum completed media-item views required by Popular on This Server
	MaxItemsPerProfile     int                    `json:"maxItemsPerProfile,omitempty"`     // Per-profile contribution cap for Recently Watched
	HideUnreleased         bool                   `json:"hideUnreleased,omitempty"`         // Filter out unreleased/in-theaters content
	Sort                   string                 `json:"sort,omitempty"`                   // Optional shelf-specific sort mode
	CalendarSources        CalendarSourceSettings `json:"calendarSources,omitempty"`        // Optional source filter for calendar-backed shelves
	AnimateLogoOnlyOnFocus bool                   `json:"animateLogoOnlyOnFocus,omitempty"` // For collection hubs, animate GIF logos only when focused on TV
	ShowCollectionTitles   bool                   `json:"showCollectionTitles,omitempty"`   // For collection hubs, show collection card titles
	ShowCollectionCounts   bool                   `json:"showCollectionCounts,omitempty"`   // For collection hubs, show collection item counts
}

// CollectionHubLink represents a configurable card in a collection hub shelf.
type CollectionHubLink struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Enabled       bool    `json:"enabled"`
	Order         int     `json:"order"`
	SourceShelfID string  `json:"sourceShelfId"`
	LogoURL       string  `json:"logoUrl,omitempty"`
	HeroArtURL    string  `json:"heroArtUrl,omitempty"`
	LogoScale     float64 `json:"logoScale,omitempty"`
	TintColor     string  `json:"tintColor,omitempty"`
}

// StreamingServiceLink represents a configurable streaming service card on the home screen.
type StreamingServiceLink struct {
	ID        string                     `json:"id"`
	Name      string                     `json:"name"`
	Enabled   bool                       `json:"enabled"`
	Order     int                        `json:"order"`
	LogoURL   string                     `json:"logoUrl"`
	LogoScale float64                    `json:"logoScale,omitempty"`
	TintColor string                     `json:"tintColor,omitempty"`
	Lists     []StreamingServiceListLink `json:"lists"`
}

// StreamingServiceListLink represents a source list behind a streaming service card.
type StreamingServiceListLink struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// CalendarSourceSettings controls source filters for calendar-backed shelf configs.
type CalendarSourceSettings struct {
	Watchlist      *bool           `json:"watchlist,omitempty"`
	History        *bool           `json:"history,omitempty"`
	Trending       *bool           `json:"trending,omitempty"`
	TopTrending    *bool           `json:"topTrending,omitempty"`
	MDBLists       *bool           `json:"mdblists,omitempty"`
	MDBListShelves map[string]bool `json:"mdblistShelves,omitempty"`
}

// ExploreCardPosition determines where the explore card is placed on shelves.
type ExploreCardPosition string

const (
	ExploreCardPositionFront ExploreCardPosition = "front" // Explore card at the beginning of the shelf
	ExploreCardPositionEnd   ExploreCardPosition = "end"   // Explore card at the end of the shelf
)

// HomeShelvesSettings controls which shelves appear on the home screen and their order.
type HomeShelvesSettings struct {
	Views                       map[string]HomeViewSettings `json:"views,omitempty"`
	Shelves                     []ShelfConfig               `json:"shelves"`
	ExploreCardPosition         ExploreCardPosition         `json:"exploreCardPosition,omitempty"`         // "front" or "end" (default)
	ItemCap                     int                         `json:"itemCap,omitempty"`                     // Max items shown per home shelf before Explore card (default 20)
	ExcludeUpcomingFromContinue bool                        `json:"excludeUpcomingFromContinue,omitempty"` // Move unreleased next-up episodes out of Continue Watching
	HomeShelfFocusModel         string                      `json:"homeShelfFocusModel,omitempty"`         // "left" (default), "center", or "right"
	// PopularOnServerWindowDays is the lookback window in days for the
	// "Popular on This Server" shelf.
	// Valid range: 7-365. Default 90.
	PopularOnServerWindowDays int `json:"popularOnServerWindowDays,omitempty"`
	// RecentlyWatchedCapPerProfile limits how many recent watch entries each
	// profile contributes to the "Recently Watched" feed. Default 3.
	RecentlyWatchedCapPerProfile    int     `json:"recentlyWatchedCapPerProfile,omitempty"`
	MobileTopShelfMode              string  `json:"mobileTopShelfMode,omitempty"`              // "default", "disabled", or "shelf"
	MobileTopShelfSourceID          string  `json:"mobileTopShelfSourceId,omitempty"`          // Shelf ID used when mobileTopShelfMode is "shelf"
	TVTopShelfMode                  string  `json:"tvTopShelfMode,omitempty"`                  // "default", "disabled", or "shelf"
	TVTopShelfSourceID              string  `json:"tvTopShelfSourceId,omitempty"`              // Shelf ID used when tvTopShelfMode is "shelf"
	DisableTvLandscapeCardExpansion bool    `json:"disableTvLandscapeCardExpansion,omitempty"` // Keep TV shelf cards in portrait when focused
	HomeShelfScale                  float64 `json:"homeShelfScale,omitempty"`                  // TV home shelf/card scale, 0.5-1.0 (default 1.0)
	HomeHeroScale                   float64 `json:"homeHeroScale,omitempty"`                   // TV upper hero/art scale, 0.5-1.0 (default 1.0)
}

// DefaultSimpleModeHomeShelfIDs is the built-in M.O.M. Mode™ home shelf order.
func DefaultSimpleModeHomeShelfIDs() []string {
	return []string{"top-ten", "continue-watching", "watch-something", "trending-movies", "trending-tv"}
}

// DefaultHomeShelfConfigs returns the built-in home shelves in their default order.
func DefaultHomeShelfConfigs() []ShelfConfig {
	return []ShelfConfig{
		{ID: "top-ten", Name: "Top 10 Today", Enabled: true, Order: 0},
		{ID: "continue-watching", Name: "Continue Watching", Enabled: true, Order: 1},
		{ID: "watch-something", Name: "Watch Something", Enabled: true, Order: 2},
		{ID: "tonight", Name: "Tonight", Enabled: false, Order: 3},
		{ID: "my-recommended", Name: "My Recommended", Enabled: true, Order: 4},
		{ID: "my-upcoming", Name: "My Upcoming", Enabled: true, Order: 5, Sort: "air-date-asc"},
		{ID: "calendar", Name: "Coming Up", Enabled: true, Order: 6},
		{ID: "my-recently-aired", Name: "My Recently Aired", Enabled: true, Order: 7, CalendarSources: CalendarSourceSettings{Watchlist: boolPtr(true), History: boolPtr(false), Trending: boolPtr(false), TopTrending: boolPtr(false), MDBLists: boolPtr(false)}},
		{ID: "watchlist", Name: "Your Watchlist", Enabled: true, Order: 8},
		{ID: "trending-movies", Name: "Trending Movies", Enabled: true, Order: 9},
		{ID: "trending-tv", Name: "Trending TV Shows", Enabled: true, Order: 10},
		{ID: "streaming-services", Name: "Streaming Services", Enabled: true, Order: 11},
		{ID: "live-favorites", Name: "Favorite Channels", Enabled: false, Order: 12},
		{ID: "recordings", Name: "Recordings", Enabled: false, Order: 13},
		{ID: "popular-on-server", Name: "Popular on This Server", Enabled: false, Order: 14, Limit: 20, ActivityWindowDays: 90, MinimumProfiles: 2},
		{ID: "recently-watched", Name: "Recently Watched", Enabled: false, Order: 15, Limit: 20, ActivityWindowDays: 14, MaxItemsPerProfile: 3},
		{ID: "permanent-prequeue", Name: "Permanent Prequeue", Enabled: false, Order: 16},
		{ID: "set-aside", Name: "Set Aside", Enabled: false, Order: 17},
	}
}

// EnsureDefaultHomeShelves adds any missing built-in shelves while preserving existing custom shelves and ordering.
func EnsureDefaultHomeShelves(shelves []ShelfConfig) ([]ShelfConfig, bool) {
	if len(shelves) == 0 {
		return DefaultHomeShelfConfigs(), true
	}

	nextShelves := append([]ShelfConfig(nil), shelves...)
	changed := false

	hasShelf := func(id string) bool {
		for _, shelf := range nextShelves {
			if shelf.ID == id {
				return true
			}
		}
		return false
	}

	// Tonight is experimental. Disable any materialized copy during startup
	// migration until it is ready to be exposed as a supported setting.
	for i := range nextShelves {
		if nextShelves[i].ID == "tonight" && nextShelves[i].Enabled {
			nextShelves[i].Enabled = false
			changed = true
		}
	}

	// Rename only legacy generated TMDB names. User-provided shelf names remain
	// untouched, including custom names for the same source types.
	for i := range nextShelves {
		shelf := &nextShelves[i]
		if !strings.EqualFold(strings.TrimSpace(shelf.Type), "tmdb") {
			continue
		}
		var nextName string
		switch strings.ToLower(strings.TrimSpace(shelf.TMDBSourceType)) {
		case "public-list":
			if shelf.Name == "TMDB List" {
				nextName = "List"
			}
		case "movie-collection":
			if shelf.Name == "TMDB Movie Collection" {
				nextName = "Movie Collection"
			}
		case "custom-discover":
			if shelf.Name == "TMDB Discover" {
				nextName = "Discover"
			}
		}
		if nextName != "" {
			shelf.Name = nextName
			changed = true
		}
	}

	if !hasShelf("top-ten") {
		// Insert at the very top (order 0), shifting everything else down
		for i := range nextShelves {
			nextShelves[i].Order++
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "top-ten",
			Name:    "Top 10 Today",
			Enabled: true,
			Order:   0,
		})
		changed = true
	}

	if !hasShelf("my-upcoming") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "my-upcoming",
			Name:    "My Upcoming",
			Enabled: true,
			Order:   insertOrder,
			Sort:    "air-date-asc",
		})
		changed = true
	} else {
		for i := range nextShelves {
			if nextShelves[i].ID == "my-upcoming" && nextShelves[i].Sort == "" {
				nextShelves[i].Sort = "air-date-asc"
				changed = true
			}
		}
	}

	if !hasShelf("my-recommended") && !hasShelf("gemini-recs") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "my-recommended",
			Name:    "My Recommended",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("calendar") {
		insertOrder := 4
		for _, shelf := range nextShelves {
			if shelf.ID == "my-upcoming" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "calendar",
			Name:    "Coming Up",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("my-recently-aired") {
		insertOrder := 5
		for _, shelf := range nextShelves {
			if shelf.ID == "calendar" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "my-recently-aired",
			Name:    "My Recently Aired",
			Enabled: true,
			Order:   insertOrder,
			CalendarSources: CalendarSourceSettings{
				Watchlist:   boolPtr(true),
				History:     boolPtr(false),
				Trending:    boolPtr(false),
				TopTrending: boolPtr(false),
				MDBLists:    boolPtr(false),
			},
		})
		changed = true
	}

	if !hasShelf("tonight") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{ID: "tonight", Name: "Tonight", Enabled: false, Order: insertOrder})
		changed = true
	}

	if !hasShelf("streaming-services") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "trending-tv" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "streaming-services",
			Name:    "Streaming Services",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("live-favorites") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "streaming-services" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "live-favorites",
			Name:    "Favorite Channels",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("recordings") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "live-favorites" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "recordings",
			Name:    "Recordings",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("popular-on-server") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "live-favorites" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:                 "popular-on-server",
			Name:               "Popular on This Server",
			Enabled:            false,
			Order:              insertOrder,
			Limit:              20,
			ActivityWindowDays: 90,
			MinimumProfiles:    2,
		})
		changed = true
	}

	if !hasShelf("recently-watched") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "popular-on-server" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:                 "recently-watched",
			Name:               "Recently Watched",
			Enabled:            false,
			Order:              insertOrder,
			Limit:              20,
			ActivityWindowDays: 14,
			MaxItemsPerProfile: 3,
		})
		changed = true
	}

	if !hasShelf("permanent-prequeue") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "recently-watched" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "permanent-prequeue",
			Name:    "Permanent Prequeue",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("set-aside") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "permanent-prequeue" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "set-aside",
			Name:    "Set Aside",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("watch-something") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "watch-something",
			Name:    "Watch Something",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	for i := range nextShelves {
		switch nextShelves[i].ID {
		case "popular-on-server":
			if nextShelves[i].Limit <= 0 {
				nextShelves[i].Limit = 20
				changed = true
			}
			if nextShelves[i].ActivityWindowDays < 7 || nextShelves[i].ActivityWindowDays > 365 {
				nextShelves[i].ActivityWindowDays = 90
				changed = true
			}
			if nextShelves[i].MinimumProfiles < 1 || nextShelves[i].MinimumProfiles > 100 {
				nextShelves[i].MinimumProfiles = 2
				changed = true
			}
		case "recently-watched":
			if nextShelves[i].Limit <= 0 {
				nextShelves[i].Limit = 20
				changed = true
			}
			if nextShelves[i].ActivityWindowDays < 1 || nextShelves[i].ActivityWindowDays > 90 {
				nextShelves[i].ActivityWindowDays = 14
				changed = true
			}
			if nextShelves[i].MaxItemsPerProfile < 1 || nextShelves[i].MaxItemsPerProfile > 20 {
				nextShelves[i].MaxItemsPerProfile = 3
				changed = true
			}
		}
	}

	return nextShelves, changed
}

// MigrateLibraryShelfConfigs converts the legacy local-library shelf shape,
// whose shelf ID doubled as its source reference, into an explicit libraryId.
func MigrateLibraryShelfConfigs(shelves []ShelfConfig) bool {
	changed := false
	for i := range shelves {
		if shelves[i].Type != "local-library" && shelves[i].Type != "library" {
			continue
		}
		if shelves[i].LibraryID == "" && strings.HasPrefix(shelves[i].ID, "local-library-") {
			shelves[i].LibraryID = strings.TrimPrefix(shelves[i].ID, "local-library-")
			changed = true
		}
		if shelves[i].Type == "local-library" {
			shelves[i].Type = "library"
			changed = true
		}
	}
	return changed
}

// HDRDVPolicy determines what HDR/DV content to exclude from search results.
type HDRDVPolicy string

const (
	// HDRDVPolicyNoExclusion excludes all HDR/DV content - only SDR allowed
	HDRDVPolicyNoExclusion HDRDVPolicy = "none"
	// HDRDVPolicyIncludeHDR allows HDR and DV profile 7/8 (DV profile 5 rejected at probe time)
	HDRDVPolicyIncludeHDR HDRDVPolicy = "hdr"
	// HDRDVPolicyIncludeHDRDV allows all content including all DV profiles - no filtering
	HDRDVPolicyIncludeHDRDV HDRDVPolicy = "hdr_dv"
)

// UnknownTrackPolicy controls whether automatic resolution should prefer files
// whose probed audio/subtitle tracks have language metadata.
type UnknownTrackPolicy string

const (
	UnknownTrackPolicyNone      UnknownTrackPolicy = "none"
	UnknownTrackPolicyAudio     UnknownTrackPolicy = "audio"
	UnknownTrackPolicySubtitles UnknownTrackPolicy = "subtitles"
	UnknownTrackPolicyBoth      UnknownTrackPolicy = "both"
)

func isValidUnknownTrackPolicy(policy UnknownTrackPolicy) bool {
	switch policy {
	case UnknownTrackPolicyNone, UnknownTrackPolicyAudio, UnknownTrackPolicySubtitles, UnknownTrackPolicyBoth:
		return true
	default:
		return false
	}
}

// FilterSettings controls content filtering preferences.
type FilterSettings struct {
	MaxSizeMovieGB         float64                  `json:"maxSizeMovieGb"`
	MaxSizeEpisodeGB       float64                  `json:"maxSizeEpisodeGb"`
	MaxResolution          string                   `json:"maxResolution"`                    // Maximum resolution (e.g., "720p", "1080p", "2160p", empty = no limit)
	HDRDVPolicy            HDRDVPolicy              `json:"hdrDvPolicy"`                      // HDR/DV inclusion policy: "none" (no exclusion), "hdr" (include HDR + DV 7/8), "hdr_dv" (include all HDR/DV)
	RequiredTerms          []string                 `json:"requiredTerms,omitempty"`          // Terms where at least one must match for a result to be kept
	FilterOutTerms         []string                 `json:"filterOutTerms"`                   // Terms to filter out from results (case-insensitive match in title)
	PreferredTerms         []string                 `json:"preferredTerms"`                   // Terms to prioritize in results (case-insensitive match in title)
	NonPreferredTerms      []string                 `json:"nonPreferredTerms"`                // Terms to derank in results (case-insensitive match in title, ranked lower but not removed)
	DownloadPreferredTerms []string                 `json:"downloadPreferredTerms,omitempty"` // Terms to strongly prioritize only for download/prequeue selection
	PreferredScraper       string                   `json:"preferredScraper,omitempty"`       // Name of the preferred torrent scraper (empty = none)
	ServicePriority        StreamingServicePriority `json:"servicePriority"`                  // Priority for service type in search results
	UnknownTrackPolicy     UnknownTrackPolicy       `json:"unknownTrackPolicy,omitempty"`     // Post-probe automatic selection preference for files with known audio/subtitle language metadata
	// AdaptivePlaybackEnabled lets each client auto-cap stream size (from its measured
	// connection speed) and HDR/DV policy (from its display capability). Clients report
	// the measurements; the caps are applied transiently at search time.
	AdaptivePlaybackEnabled bool `json:"adaptivePlaybackEnabled,omitempty"`
	// AdaptiveTargetBufferFactor is the fraction of measured throughput a file's average
	// bitrate may consume and still be considered comfortably streamable (0-1, default 0.7).
	AdaptiveTargetBufferFactor float64 `json:"adaptiveTargetBufferFactor,omitempty"`
	// RealDebridRestrictedTermsFilterEnabled skips Real-Debrid resolution for
	// release titles matching the known restricted-file pattern. The candidate
	// remains eligible for other debrid providers and Usenet.
	RealDebridRestrictedTermsFilterEnabled bool `json:"realDebridRestrictedTermsFilterEnabled"`
	// SplitByService enables Debrid/Usenet overrides for ranking/filtering fields.
	SplitByService bool            `json:"splitByService,omitempty"`
	Debrid         *FilterSettings `json:"debrid,omitempty"`
	Usenet         *FilterSettings `json:"usenet,omitempty"`
}

// AnimeFilteringSettings controls anime-specific language preferences.
type AnimeFilteringSettings struct {
	AnimeLanguageEnabled   bool   `json:"animeLanguageEnabled"`   // When enabled, boost preferred language and derank others for anime content
	AnimePreferredLanguage string `json:"animePreferredLanguage"` // ISO 639-2/B code for preferred anime language (e.g. "eng")
}

// UISettings captures user interface preferences shared with the clients.
type UISettings struct {
	LoadingAnimationEnabled                   bool `json:"loadingAnimationEnabled"`
	NavigationTabVisibilityIncludesSystemTabs bool `json:"navigationTabVisibilityIncludesSystemTabs,omitempty"`
	NavigationTabVisibilityIncludesWatchlist  bool `json:"navigationTabVisibilityIncludesWatchlist,omitempty"`
	NavigationTabVisibilityIncludesSports     bool `json:"navigationTabVisibilityIncludesSports,omitempty"`
	// UserEditableSettings is the server-owner allowlist of global setting paths
	// that may be presented in authenticated client settings screens.
	UserEditableSettings        []string `json:"userEditableSettings,omitempty"`
	OnboardingCompleted         bool     `json:"onboardingCompleted,omitempty"`
	OnboardingSkipped           bool     `json:"onboardingSkipped,omitempty"`
	OnboardingCompletedAt       string   `json:"onboardingCompletedAt,omitempty"`
	OnboardingSkippedAt         string   `json:"onboardingSkippedAt,omitempty"`
	AdminWalkthroughDismissed   bool     `json:"adminWalkthroughDismissed,omitempty"`
	AdminWalkthroughDismissedAt string   `json:"adminWalkthroughDismissedAt,omitempty"`
}

// DisplaySettings controls UI display preferences.
type DisplaySettings struct {
	// BadgeVisibility controls which badges appear on media cards.
	// Valid values: "watchProgress", "releaseStatus", "watchState", "unwatchedCount"
	BadgeVisibility []string `json:"badgeVisibility"`
	// NavigationTabVisibility controls which app navigation tabs are shown.
	// Valid values: "home", "watchlist", "search", "lists", "live", "sports", "profiles", "downloads", "settings", "admin"
	NavigationTabVisibility []string `json:"navigationTabVisibility,omitempty"`
	// WatchStateIconStyle controls the color of watch state icons.
	// "colored" (default) = green/yellow circles, "white" = all white circles
	WatchStateIconStyle string `json:"watchStateIconStyle"`
	// HideWatched filters out fully watched content from trending shelves and custom lists.
	HideWatched bool `json:"hideWatched,omitempty"`
	// IncludeUnreleasedMoviesInLists keeps unreleased/upcoming movies in list-style shelves and list APIs.
	IncludeUnreleasedMoviesInLists bool `json:"includeUnreleasedMoviesInLists"`
	// IncludeUnreleasedShowsInLists keeps unreleased/upcoming shows in list-style shelves and list APIs.
	IncludeUnreleasedShowsInLists bool `json:"includeUnreleasedShowsInLists"`
	// IncludeUnreleasedMoviesInSearch keeps unreleased/upcoming movies in metadata search results.
	IncludeUnreleasedMoviesInSearch bool `json:"includeUnreleasedMoviesInSearch"`
	// IncludeUnreleasedShowsInSearch keeps unreleased/upcoming shows in metadata search results.
	IncludeUnreleasedShowsInSearch bool `json:"includeUnreleasedShowsInSearch"`
	// AlwaysShowProfileSelector forces the profile picker on every app open / un-background.
	AlwaysShowProfileSelector bool `json:"alwaysShowProfileSelector"`
	// BypassFilteringForAIOStreamsOnly skips mediastorm filtering/ranking when AIOStreams is the only active search source.
	BypassFilteringForAIOStreamsOnly bool `json:"bypassFilteringForAioStreamsOnly"`
	// ShowParsedBadges shows parsed metadata badges instead of raw titles in manual selection.
	ShowParsedBadges bool `json:"showParsedBadges,omitempty"`
	// ShowStreamSourceInfo displays stream service and debrid provider information in selection and playback UI.
	ShowStreamSourceInfo bool `json:"showStreamSourceInfo"`
	// CleanPosters hides text overlays and gradient backgrounds on poster cards.
	CleanPosters bool `json:"cleanPosters,omitempty"`
	// DisableMobileTopCarousel hides the top hero carousel on mobile home.
	DisableMobileTopCarousel bool `json:"disableMobileTopCarousel,omitempty"`
	// HideContinueWatchingHeroMetadata hides year and overview text from the TV home hero for Continue Watching.
	HideContinueWatchingHeroMetadata bool `json:"hideContinueWatchingHeroMetadata,omitempty"`
	// MoveDetailsRatingsToMetadata moves TV Details ratings from beneath the poster to the title metadata area.
	MoveDetailsRatingsToMetadata bool `json:"moveDetailsRatingsToMetadata,omitempty"`
	// HideDetailsPoster hides the poster on the TV Details page.
	HideDetailsPoster bool `json:"hideDetailsPoster,omitempty"`
	// ShowDetailsPrequeueFilename shows the prequeued release filename beneath the native TV Details button row.
	ShowDetailsPrequeueFilename bool `json:"showDetailsPrequeueFilename,omitempty"`
	// ShowDetailsSelectedTracks shows the audio and subtitle tracks playback will use beneath the native TV Details button row.
	ShowDetailsSelectedTracks bool `json:"showDetailsSelectedTracks,omitempty"`
	// HideTVDrawerRail fully hides the collapsed TV navigation drawer instead of leaving its icon rail visible.
	HideTVDrawerRail bool `json:"hideTvDrawerRail,omitempty"`
	// SimpleMode reduces the frontend to essential browsing and playback choices.
	SimpleMode bool `json:"simpleMode,omitempty"`
	// SimpleModeHomeShelves is the ordered list of configured home shelf IDs shown in M.O.M. Mode™.
	SimpleModeHomeShelves []string `json:"simpleModeHomeShelves,omitempty"`
	// DisableTVHomeCardDimming keeps trailing home shelf cards fully visible on TV platforms.
	DisableTVHomeCardDimming bool `json:"disableTvHomeCardDimming,omitempty"`
	// EnableAnimations controls application UI motion such as animated scrolling and transitions.
	EnableAnimations bool `json:"enableAnimations"`
	// EnableHeroArtPanning animates TV hero artwork with a slow pan/zoom effect.
	EnableHeroArtPanning bool `json:"enableHeroArtPanning"`
	// EnableHeroArtRotation cycles through alternate TV hero artwork.
	EnableHeroArtRotation bool `json:"enableHeroArtRotation"`
	// ShowSeriesBackdropForMissingEpisodeArt uses show landscape art when an episode thumbnail is unavailable.
	ShowSeriesBackdropForMissingEpisodeArt bool `json:"showSeriesBackdropForMissingEpisodeArt,omitempty"`
	// BlurUnwatchedEpisodeThumbnails blurs Details-page thumbnails for unwatched episodes.
	BlurUnwatchedEpisodeThumbnails bool `json:"blurUnwatchedEpisodeThumbnails,omitempty"`
	// BlurUnwatchedEpisodeThumbnailsIncludeCurrent applies thumbnail blurring to the selected/current episode too.
	BlurUnwatchedEpisodeThumbnailsIncludeCurrent bool `json:"blurUnwatchedEpisodeThumbnailsIncludeCurrent,omitempty"`
	// BlurUnwatchedEpisodeOverviews blurs Details-page overview text for unwatched episodes.
	BlurUnwatchedEpisodeOverviews bool `json:"blurUnwatchedEpisodeOverviews,omitempty"`
	// BlurUnwatchedEpisodeOverviewsIncludeCurrent applies overview blurring to the selected/current episode too.
	BlurUnwatchedEpisodeOverviewsIncludeCurrent bool `json:"blurUnwatchedEpisodeOverviewsIncludeCurrent,omitempty"`
	// AppLanguage overrides the app UI language (ISO 639-1 code, e.g. "en", "fr"). Empty = use device locale.
	AppLanguage string `json:"appLanguage,omitempty"`
	// Appearance controls app-wide visual accessibility and theming preferences.
	Appearance AppearanceSettings `json:"appearance,omitempty"`
	// Branding controls runtime-customizable app branding images.
	Branding BrandingSettings `json:"branding,omitempty"`
}

// BrandingSettings controls runtime-customizable app branding images.
type BrandingSettings struct {
	HomeTVImageURL     string `json:"homeTvImageUrl,omitempty"`     // Recommended 2330x1000 or equivalent 2.33:1 TV-safe crop
	HomeMobileLogoURL  string `json:"homeMobileLogoUrl,omitempty"`  // Recommended 1280x768 to match the bundled mobile branding image
	SettingsTVImageURL string `json:"settingsTvImageUrl,omitempty"` // Recommended 1200x1200 square image
	WebIconURL         string `json:"webIconUrl,omitempty"`         // Recommended 256x256 square icon for web UI favicon/nav
	LoadingLogoURL     string `json:"loadingLogoUrl,omitempty"`     // Recommended 800x320 transparent PNG or wide logo
	// WizardSourceURL holds the original uncropped image uploaded via the
	// branding wizard so it can be reloaded and re-cropped later without
	// re-selecting the file. Not a user-facing branding surface.
	WizardSourceURL string `json:"wizardSourceUrl,omitempty"`
}

// AppearanceSettings controls app-wide visual accessibility and theming preferences.
type AppearanceSettings struct {
	FontScale            *float64 `json:"fontScale,omitempty"`            // App text scale multiplier (1.0 = default)
	AccentColor          string   `json:"accentColor,omitempty"`          // Primary accent color as #RRGGBB
	TextColor            string   `json:"textColor,omitempty"`            // Primary text color as #RRGGBB
	SecondaryTextColor   string   `json:"secondaryTextColor,omitempty"`   // Secondary text color as #RRGGBB
	BackgroundColor      string   `json:"backgroundColor,omitempty"`      // Page background color as #RRGGBB
	ModalBackgroundColor string   `json:"modalBackgroundColor,omitempty"` // Modal background color as #RRGGBB
	ButtonStyle          string   `json:"buttonStyle,omitempty"`          // "soft", "outlined", or "filled"
	ButtonRadius         string   `json:"buttonRadius,omitempty"`         // "square", "rounded", or "pill"
	HighContrast         *bool    `json:"highContrast,omitempty"`         // Strengthen text/borders/background contrast
	ReduceOverlays       *bool    `json:"reduceOverlays,omitempty"`       // Prefer flatter, less translucent surfaces
}

// SubtitleSettings defines subtitle provider configuration.
type SubtitleSettings struct {
	OpenSubtitlesUsername string `json:"openSubtitlesUsername"`
	OpenSubtitlesPassword string `json:"openSubtitlesPassword"`
	SubDLAPIKey           string `json:"subdlApiKey,omitempty"`
	SubSourceAPIKey       string `json:"subsourceApiKey,omitempty"`
	EnableTranslatedSubs  bool   `json:"enableTranslatedSubs"`
}

// MDBListAccount represents a registered MDBList account with its API key.
type MDBListAccount struct {
	ID             string `json:"id"`                       // UUID for this account
	Name           string `json:"name"`                     // Display name
	APIKey         string `json:"apiKey"`                   // MDBList API key
	OwnerAccountID string `json:"ownerAccountId,omitempty"` // Login account that owns this integration
}

// PublicMetaDBAccount keeps API credentials on the server, outside shelf data.
type PublicMetaDBAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	APIKey         string `json:"apiKey"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
}

type PublicMetaDBSettings struct {
	Accounts []PublicMetaDBAccount `json:"accounts,omitempty"`
}

func (s PublicMetaDBSettings) GetAccountByID(id string) *PublicMetaDBAccount {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			return &s.Accounts[i]
		}
	}
	return nil
}

// MDBListSettings defines MDBList integration for aggregated ratings and scrobbling.
type MDBListSettings struct {
	APIKey         string           `json:"apiKey"` // Legacy global API key (used for ratings when no accounts configured)
	Enabled        bool             `json:"enabled"`
	EnabledRatings []string         `json:"enabledRatings"`     // Which rating sources to display: trakt, imdb, tmdb, letterboxd, tomatoes, audience, metacritic
	Accounts       []MDBListAccount `json:"accounts,omitempty"` // Registered MDBList accounts
}

// GetAccountByID returns an MDBList account by its ID, or nil if not found.
func (m *MDBListSettings) GetAccountByID(id string) *MDBListAccount {
	for i := range m.Accounts {
		if m.Accounts[i].ID == id {
			return &m.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing MDBList account or adds it if not found.
func (m *MDBListSettings) UpdateAccount(account MDBListAccount) {
	for i := range m.Accounts {
		if m.Accounts[i].ID == account.ID {
			m.Accounts[i] = account
			return
		}
	}
	m.Accounts = append(m.Accounts, account)
}

// RemoveAccount removes an MDBList account by ID.
func (m *MDBListSettings) RemoveAccount(id string) bool {
	for i := range m.Accounts {
		if m.Accounts[i].ID == id {
			m.Accounts = append(m.Accounts[:i], m.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// TraktAccount represents a registered Trakt account with its own credentials and OAuth tokens.
type TraktAccount struct {
	ID                string `json:"id"`                          // UUID for this account
	Name              string `json:"name"`                        // Display name (defaults to Trakt username)
	OwnerAccountID    string `json:"ownerAccountId,omitempty"`    // Login account that owns this Trakt account (empty = master/shared)
	ClientID          string `json:"clientId"`                    // Trakt API client ID
	ClientSecret      string `json:"clientSecret"`                // Trakt API client secret
	AccessToken       string `json:"accessToken,omitempty"`       // OAuth access token
	RefreshToken      string `json:"refreshToken,omitempty"`      // OAuth refresh token
	ExpiresAt         int64  `json:"expiresAt,omitempty"`         // Unix timestamp when access token expires
	Username          string `json:"username,omitempty"`          // Trakt username (populated after OAuth)
	ScrobblingEnabled bool   `json:"scrobblingEnabled,omitempty"` // Whether to scrobble for profiles using this account
}

// TraktSettings defines Trakt integration configuration.
type TraktSettings struct {
	// Accounts is the list of registered Trakt accounts
	Accounts []TraktAccount `json:"accounts,omitempty"`

	// Legacy fields - kept for migration, will be moved to Accounts on load
	ClientID          string `json:"clientId,omitempty"`
	ClientSecret      string `json:"clientSecret,omitempty"`
	AccessToken       string `json:"accessToken,omitempty"`
	RefreshToken      string `json:"refreshToken,omitempty"`
	ExpiresAt         int64  `json:"expiresAt,omitempty"`
	Username          string `json:"username,omitempty"`
	ScrobblingEnabled bool   `json:"scrobblingEnabled,omitempty"`
}

// SimklAccount represents a registered Simkl account with app credentials and a user token.
type SimklAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
	ClientID       string `json:"clientId"`
	ClientSecret   string `json:"clientSecret,omitempty"`
	AccessToken    string `json:"accessToken,omitempty"`
	Username       string `json:"username,omitempty"`
	// AUTH V2 apps (Simkl's default for new apps) get 7-day access tokens
	// renewed with a refresh token. V1 (PIN) tokens leave these empty.
	AuthVersion  string `json:"authVersion,omitempty"` // "v2" for AUTH V2 grants
	RefreshToken string `json:"refreshToken,omitempty"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"` // access token expiry, unix seconds
}

// SimklSettings defines Simkl integration configuration.
type SimklSettings struct {
	Accounts []SimklAccount `json:"accounts,omitempty"`
}

// ScrobAccount represents a user on a self-hosted Scrob instance. The API key
// is sufficient for inbound history reads. Username/password are optional and
// are used to obtain Scrob's short-lived bearer token for outbound writes.
type ScrobAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
	BaseURL        string `json:"baseUrl"`
	APIKey         string `json:"apiKey"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	TOTPSecret     string `json:"totpSecret,omitempty"`
}

// ScrobSettings defines self-hosted Scrob integrations.
type ScrobSettings struct {
	Accounts []ScrobAccount `json:"accounts,omitempty"`
}

func (s *ScrobSettings) GetAccountByID(id string) *ScrobAccount {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			return &s.Accounts[i]
		}
	}
	return nil
}

func (s *ScrobSettings) RemoveAccount(id string) bool {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// GetAccountByID returns a Simkl account by its ID, or nil if not found.
func (s *SimklSettings) GetAccountByID(id string) *SimklAccount {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			return &s.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing Simkl account or adds it if not found.
func (s *SimklSettings) UpdateAccount(account SimklAccount) {
	for i := range s.Accounts {
		if s.Accounts[i].ID == account.ID {
			s.Accounts[i] = account
			return
		}
	}
	s.Accounts = append(s.Accounts, account)
}

// RemoveAccount removes a Simkl account by ID.
func (s *SimklSettings) RemoveAccount(id string) bool {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// GetAccountByID returns a Trakt account by its ID, or nil if not found.
func (t *TraktSettings) GetAccountByID(id string) *TraktAccount {
	for i := range t.Accounts {
		if t.Accounts[i].ID == id {
			return &t.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing account or adds it if not found.
func (t *TraktSettings) UpdateAccount(account TraktAccount) {
	for i := range t.Accounts {
		if t.Accounts[i].ID == account.ID {
			t.Accounts[i] = account
			return
		}
	}
	t.Accounts = append(t.Accounts, account)
}

// RemoveAccount removes an account by ID.
func (t *TraktSettings) RemoveAccount(id string) bool {
	for i := range t.Accounts {
		if t.Accounts[i].ID == id {
			t.Accounts = append(t.Accounts[:i], t.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// PlexSettings defines Plex integration configuration.
// PlexAccount represents a registered Plex account with its auth token.
type PlexAccount struct {
	ID             string `json:"id"`                       // UUID for this account
	Name           string `json:"name"`                     // Display name
	OwnerAccountID string `json:"ownerAccountId,omitempty"` // Login account that owns this Plex account
	AuthToken      string `json:"authToken,omitempty"`      // Plex auth token
	Username       string `json:"username,omitempty"`       // Plex username
	UserID         int    `json:"userId,omitempty"`         // Plex user ID (for filtering watch history)
}

type PlexSettings struct {
	// Accounts is the list of registered Plex accounts
	Accounts []PlexAccount `json:"accounts,omitempty"`

	// Legacy fields - kept for migration
	AuthToken string `json:"authToken,omitempty"`
	Username  string `json:"username,omitempty"`
}

// GetAccountByID returns a Plex account by its ID.
func (p *PlexSettings) GetAccountByID(id string) *PlexAccount {
	for i := range p.Accounts {
		if p.Accounts[i].ID == id {
			return &p.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing Plex account.
func (p *PlexSettings) UpdateAccount(account PlexAccount) {
	for i := range p.Accounts {
		if p.Accounts[i].ID == account.ID {
			p.Accounts[i] = account
			return
		}
	}
}

// RemoveAccount removes a Plex account by ID.
func (p *PlexSettings) RemoveAccount(id string) bool {
	for i := range p.Accounts {
		if p.Accounts[i].ID == id {
			p.Accounts = append(p.Accounts[:i], p.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// JellyfinBridgeSettings controls the optional Jellyfin-compatible server that
// lets stock Jellyfin clients (web, Android TV, Swiftfin, …) browse and play
// mediastorm content. It listens on its own port; changes need a restart.
type JellyfinBridgeSettings struct {
	Enabled    bool   `json:"enabled"`
	Host       string `json:"host,omitempty"`
	Port       int    `json:"port,omitempty"`       // default 8096
	ServerName string `json:"serverName,omitempty"` // shown in client server lists
	// ServerID is the stable Jellyfin server GUID (32 hex). Generated on first start.
	ServerID string `json:"serverId,omitempty"`
	// AllowPinLogin lets a profile PIN be used as the Jellyfin password.
	AllowPinLogin bool `json:"allowPinLogin"`
	// ShowUserList lists profiles ("account/profile") to anonymous clients
	// on the sign-in screen. Off by default: the list names account logins.
	// Without it, users type the name or use Quick Connect.
	ShowUserList bool `json:"showUserList"`
	// TrustedProxies lists reverse-proxy addresses/CIDRs whose
	// X-Forwarded-For header identifies the real client (loopback is always
	// trusted). Needed for per-client login limits behind a Docker proxy.
	TrustedProxies []string `json:"trustedProxies,omitempty"`
	// BaseURL is Jellyfin's "BaseUrl": a path prefix such as "/jellyfin"
	// for a reverse proxy that serves the bridge under a subpath without
	// stripping it. The bridge answers with and without it.
	BaseURL string `json:"baseUrl,omitempty"`
	// PlaybackInfoWaitSeconds bounds how long PlaybackInfo blocks on stream resolution.
	PlaybackInfoWaitSeconds int  `json:"playbackInfoWaitSeconds,omitempty"`
	UDPDiscovery            bool `json:"udpDiscovery"`
	// QuickConnect lets a signed-in user approve another device (e.g. a TV)
	// by entering the code it shows.
	QuickConnect bool `json:"quickConnect"`
	// CopyHEVC, CopyHDR and CopyDolbyVision let stable copy sessions pass
	// HEVC/AV1, HDR10/HLG and Dolby Vision through to clients that declare
	// them, instead of transcoding to SDR H.264.
	CopyHEVC        bool `json:"copyHevc"`
	CopyHDR         bool `json:"copyHdr"`
	CopyDolbyVision bool `json:"copyDolbyVision"`
	// DisableVideoTranscoding never re-encodes video for Jellyfin clients
	// when on: it is copied whatever the client declared, and a stream that
	// cannot be copied does not play; Live TV is then passed through as
	// received. Inherit follows the server-wide setting (Transmux), off
	// transcodes for Jellyfin apps even when the server-wide setting refuses.
	DisableVideoTranscoding TranscodingSwitch `json:"disableVideoTranscoding"`
	// DisableAudioTranscoding keeps every audio track as it is, also when
	// the video is transcoded; inherit and off as for the video.
	DisableAudioTranscoding TranscodingSwitch `json:"disableAudioTranscoding"`
	// ServerVideoCopy and ServerAudioCopy are the server-wide switches
	// (Transmux), filled in when the bridge reads its settings, for the
	// switches above that inherit them.
	ServerVideoCopy bool `json:"-"`
	ServerAudioCopy bool `json:"-"`
	// AvoidVideoTranscoding makes the automatic version skip down
	// mediastorm's ranking to a release whose video the client can play
	// without transcoding, when the first choice would need it. Inherit
	// follows the server-wide setting (Transmux); it replaces the older
	// autoAvoidVideoTranscoding boolean (false reads as off).
	AvoidVideoTranscoding PreferenceSwitch `json:"avoidVideoTranscoding"`
	// ServerAvoidVideoTranscoding is the server-wide setting, filled in like
	// ServerVideoCopy.
	ServerAvoidVideoTranscoding bool `json:"-"`
	// ReleaseVersions is how many of mediastorm's top-ranked releases movies
	// and episodes offer as versions (0: no version choice, Auto only).
	ReleaseVersions int `json:"releaseVersions"`
	// WebClientDir is the jellyfin-web build served at /web (default: the
	// copy shipped in the image, /app/jellyfin-web).
	WebClientDir string `json:"webClientDir,omitempty"`
	// WebClientAutoUpdate downloads the official jellyfin-web build of the
	// supported major version into the cache, keeps it updated (daily) and
	// serves it at /web instead of WebClientDir.
	WebClientAutoUpdate bool `json:"webClientAutoUpdate,omitempty"`
}

// JellyfinAccount represents a connected Jellyfin server account.
type JellyfinAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
	ServerURL      string `json:"serverUrl"`
	Token          string `json:"token,omitempty"`
	UserID         string `json:"userId,omitempty"`
	Username       string `json:"username,omitempty"`
}

// JellyfinSettings contains Jellyfin integration configuration.
type JellyfinSettings struct {
	Accounts []JellyfinAccount `json:"accounts,omitempty"`
}

// GetAccountByID returns a pointer to the Jellyfin account with the given ID, or nil.
func (j *JellyfinSettings) GetAccountByID(id string) *JellyfinAccount {
	for i := range j.Accounts {
		if j.Accounts[i].ID == id {
			return &j.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount replaces the account with the matching ID.
func (j *JellyfinSettings) UpdateAccount(account JellyfinAccount) {
	for i := range j.Accounts {
		if j.Accounts[i].ID == account.ID {
			j.Accounts[i] = account
			return
		}
	}
}

// RemoveAccount removes a Jellyfin account by ID.
func (j *JellyfinSettings) RemoveAccount(id string) bool {
	for i := range j.Accounts {
		if j.Accounts[i].ID == id {
			j.Accounts = append(j.Accounts[:i], j.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// ScheduledTaskType defines the type of scheduled task
type ScheduledTaskType string

const (
	ScheduledTaskTypePlexWatchlistSync     ScheduledTaskType = "plex_watchlist_sync"
	ScheduledTaskTypeTraktListSync         ScheduledTaskType = "trakt_list_sync"
	ScheduledTaskTypeEPGRefresh            ScheduledTaskType = "epg_refresh"
	ScheduledTaskTypePlaylistRefresh       ScheduledTaskType = "playlist_refresh"
	ScheduledTaskTypeBackup                ScheduledTaskType = "backup"
	ScheduledTaskTypeLocalMediaScan        ScheduledTaskType = "local_media_scan"
	ScheduledTaskTypeTraktHistorySync      ScheduledTaskType = "trakt_history_sync"
	ScheduledTaskTypeSimklHistorySync      ScheduledTaskType = "simkl_history_sync"
	ScheduledTaskTypeSimklWatchlistSync    ScheduledTaskType = "simkl_watchlist_sync"
	ScheduledTaskTypePrewarm               ScheduledTaskType = "prewarm"
	ScheduledTaskTypePlexHistorySync       ScheduledTaskType = "plex_history_sync"
	ScheduledTaskTypeJellyfinFavoritesSync ScheduledTaskType = "jellyfin_favorites_sync"
	ScheduledTaskTypeJellyfinHistorySync   ScheduledTaskType = "jellyfin_history_sync"
	ScheduledTaskTypeMDBListWatchlistSync  ScheduledTaskType = "mdblist_watchlist_sync"
	ScheduledTaskTypeMDBListHistorySync    ScheduledTaskType = "mdblist_history_sync"
	ScheduledTaskTypeScrobHistorySync      ScheduledTaskType = "scrob_history_sync"
	ScheduledTaskTypeScrobWatchlistSync    ScheduledTaskType = "scrob_watchlist_sync"
	// ScheduledTaskTypeQualityPresetSync checks quality presets whose own
	// schedule (daily/weekly) is due for an upstream update.
	ScheduledTaskTypeQualityPresetSync ScheduledTaskType = "quality_preset_sync"
)

const ScheduledTaskLocalMediaAllLibraries = "__all__"

// BackupRetentionSettings controls how backups are automatically cleaned up
type BackupRetentionSettings struct {
	RetentionDays  int `json:"retentionDays"`  // Delete backups older than X days (0 = never auto-delete)
	RetentionCount int `json:"retentionCount"` // Keep at most X backups (0 = unlimited)
}

// ScheduledTaskFrequency defines how often a task runs
type ScheduledTaskFrequency string

const (
	ScheduledTaskFrequency1Min    ScheduledTaskFrequency = "1min"
	ScheduledTaskFrequency5Min    ScheduledTaskFrequency = "5min"
	ScheduledTaskFrequency15Min   ScheduledTaskFrequency = "15min"
	ScheduledTaskFrequency30Min   ScheduledTaskFrequency = "30min"
	ScheduledTaskFrequencyHourly  ScheduledTaskFrequency = "hourly"
	ScheduledTaskFrequency6Hours  ScheduledTaskFrequency = "6hours"
	ScheduledTaskFrequency12Hours ScheduledTaskFrequency = "12hours"
	ScheduledTaskFrequencyDaily   ScheduledTaskFrequency = "daily"
	ScheduledTaskFrequencyOnce    ScheduledTaskFrequency = "once"
)

// ScheduledTaskStatus represents the last run status
type ScheduledTaskStatus string

const (
	ScheduledTaskStatusPending ScheduledTaskStatus = "pending"
	ScheduledTaskStatusRunning ScheduledTaskStatus = "running"
	ScheduledTaskStatusSuccess ScheduledTaskStatus = "success"
	ScheduledTaskStatusError   ScheduledTaskStatus = "error"
)

// DryRunDetails contains the results of a dry run sync operation
type DryRunDetails struct {
	ToAdd    []DryRunItem `json:"toAdd,omitempty"`
	ToRemove []DryRunItem `json:"toRemove,omitempty"`
}

// DryRunItem represents a single item in dry run results
type DryRunItem struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	ID        string `json:"id"`
}

// ScheduledTask represents a single scheduled task configuration
type ScheduledTask struct {
	ID            string                 `json:"id"`
	Type          ScheduledTaskType      `json:"type"`
	Name          string                 `json:"name"`
	Enabled       bool                   `json:"enabled"`
	Frequency     ScheduledTaskFrequency `json:"frequency"`
	Config        map[string]string      `json:"config"` // Task-specific config (e.g., plexAccountId, profileId)
	LastRunAt     *time.Time             `json:"lastRunAt,omitempty"`
	LastStatus    ScheduledTaskStatus    `json:"lastStatus"`
	LastError     string                 `json:"lastError,omitempty"`
	ItemsImported int                    `json:"itemsImported,omitempty"`
	// DryRunDetails is kept out of settings.json (it can be megabytes); it lives
	// in a sidecar file, see LoadDryRunDetails. HasDryRunDetails records that
	// the last run was a dry run.
	DryRunDetails    *DryRunDetails `json:"-"`
	HasDryRunDetails bool           `json:"hasDryRunDetails,omitempty"`
	CreatedAt        time.Time      `json:"createdAt"`
}

// ScheduledTasksSettings contains all scheduled task configurations
type ScheduledTasksSettings struct {
	Tasks                []ScheduledTask `json:"tasks"`
	CheckIntervalSeconds int             `json:"checkIntervalSeconds"` // How often scheduler checks for due tasks (default: 60)
}

// NetworkSettings configures network-aware backend URL switching.
// When the device is connected to the home WiFi network (matching HomeWifiSSID),
// the frontend will use HomeBackendUrl. Otherwise, it uses RemoteBackendUrl.
// This allows seamless switching between local and remote access.
type NetworkSettings struct {
	HomeWifiSSID     string `json:"homeWifiSSID"`     // WiFi SSID to detect for home network (e.g., "MyHomeWiFi")
	HomeBackendUrl   string `json:"homeBackendUrl"`   // Backend URL when on home WiFi (e.g., "http://192.168.1.100:7777/api")
	RemoteBackendUrl string `json:"remoteBackendUrl"` // Backend URL when on mobile/other networks (e.g., "https://myserver.com:7777/api")
}

// QualityPresetSimple selects the simple filtering and ranking settings
// instead of a quality preset.
const QualityPresetSimple = "simple"

// QualityPresetLocal plays the profile's copy of a title from a local library
// instead of searching: the "Library copy" choice, offered (and the default)
// only for titles a local library has.
const QualityPresetLocal = "local"

// QualityPresetSource is a TRaSH-format snapshot source.
type QualityPresetSource struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // github, url, bundled
	Repo     string `json:"repo,omitempty"`
	Ref      string `json:"ref,omitempty"`
	URL      string `json:"url,omitempty"`
	Priority int    `json:"priority"`
	Enabled  bool   `json:"enabled"`
}

// QualityPresetsSettings controls quality presets.
type QualityPresetsSettings struct {
	// Disabled switches quality presets off server-wide: every search uses
	// the simple ranking, apps offer no picker and presets are not synced.
	// The presets and all selections are kept for when it is switched on.
	Disabled bool `json:"disabled,omitempty"`
	// MoviePreset and SeriesPreset are preset IDs; "" or "simple" use the
	// simple filtering and ranking settings.
	MoviePreset  string `json:"moviePreset,omitempty"`
	SeriesPreset string `json:"seriesPreset,omitempty"`
	// AnimeMoviePreset and AnimeSeriesPreset rank anime titles; "" falls
	// back to MoviePreset and SeriesPreset.
	AnimeMoviePreset  string `json:"animeMoviePreset,omitempty"`
	AnimeSeriesPreset string `json:"animeSeriesPreset,omitempty"`
	// AnimeOnlyInPickers hides presets meant for every title (and the
	// simple ranking) from version pickers on anime titles, leaving the
	// anime presets.
	AnimeOnlyInPickers bool `json:"animeOnlyInPickers,omitempty"`
	// AllowRequestOverride lets clients pick another preset per search,
	// for example while choosing the stream for an episode.
	AllowRequestOverride bool `json:"allowRequestOverride"`
	// PickerPresets are the choices offered in version pickers (the web
	// player's release list and the version menu of Jellyfin clients), in
	// order: preset IDs and QualityPresetSimple. Searches may always use
	// them, even when AllowRequestOverride is off.
	PickerPresets []string `json:"pickerPresets,omitempty"`
	// HiddenByDefault are offered presets that profiles' version pickers
	// leave out unless a profile shows them itself.
	HiddenByDefault []string `json:"hiddenByDefault,omitempty"`
	// IgnoreLibraryCopies: playing a catalog title always searches. By
	// default a title one of the profile's local libraries has plays from
	// there (QualityPresetLocal), unless another preset is picked for it.
	IgnoreLibraryCopies bool `json:"ignoreLibraryCopies,omitempty"`
	// Sources are the TRaSH-format snapshot sources, merged by priority
	// (lower first). Empty means TRaSH-Guides on GitHub.
	Sources []QualityPresetSource `json:"sources,omitempty"`
}

// OffersInPicker reports whether id (a preset ID or QualityPresetSimple) is
// offered in version pickers.
func (q QualityPresetsSettings) OffersInPicker(id string) bool {
	if q.Disabled {
		return false
	}
	id = strings.TrimSpace(id)
	for _, offered := range q.PickerPresets {
		if strings.EqualFold(offered, id) {
			return id != ""
		}
	}
	return false
}

// HidesByDefault reports whether offered preset id is hidden in profiles'
// pickers until a profile shows it.
func (q QualityPresetsSettings) HidesByDefault(id string) bool {
	id = strings.TrimSpace(id)
	for _, hidden := range q.HiddenByDefault {
		if strings.EqualFold(strings.TrimSpace(hidden), id) {
			return id != ""
		}
	}
	return false
}

// AllowsRequestPreset reports whether a single search may ask for id
// instead of the preset its profile and device would use.
func (q QualityPresetsSettings) AllowsRequestPreset(id string) bool {
	return !q.Disabled && strings.TrimSpace(id) != "" && (q.AllowRequestOverride || q.OffersInPicker(id))
}

// RankingCriterionID identifies a ranking criterion.
type RankingCriterionID string

const (
	RankingServicePriority   RankingCriterionID = "service-priority"
	RankingPreferredTerms    RankingCriterionID = "preferred-terms"
	RankingNonPreferredTerms RankingCriterionID = "non-preferred-terms"
	RankingResolution        RankingCriterionID = "resolution"
	RankingLanguage          RankingCriterionID = "language"
	RankingSize              RankingCriterionID = "size"
	RankingPreferredScraper  RankingCriterionID = "preferred-scraper"
)

// RankingCriterion represents a single ranking criterion with its configuration.
type RankingCriterion struct {
	ID      RankingCriterionID `json:"id"`
	Name    string             `json:"name"`
	Enabled bool               `json:"enabled"`
	Order   int                `json:"order"`
}

// RankingSettings holds the ordered list of ranking criteria.
type RankingSettings struct {
	Criteria           []RankingCriterion `json:"criteria"`
	NewestReleaseFirst bool               `json:"newestReleaseFirst,omitempty"`
	PreferSameRelease  bool               `json:"preferSameRelease,omitempty"` // series prequeue keeps the last release group
	SplitByService     bool               `json:"splitByService,omitempty"`
	Debrid             *RankingSettings   `json:"debrid,omitempty"`
	Usenet             *RankingSettings   `json:"usenet,omitempty"`
}

// DefaultRankingCriteria returns the default ranking criteria in their default order.
func DefaultRankingCriteria() []RankingCriterion {
	return []RankingCriterion{
		{ID: RankingServicePriority, Name: "Service Priority", Enabled: true, Order: 0},
		{ID: RankingPreferredTerms, Name: "Preferred Terms", Enabled: true, Order: 1},
		{ID: RankingNonPreferredTerms, Name: "Non-Preferred Terms", Enabled: true, Order: 2},
		{ID: RankingResolution, Name: "Resolution", Enabled: true, Order: 3},
		{ID: RankingLanguage, Name: "Language", Enabled: true, Order: 4},
		{ID: RankingSize, Name: "File Size", Enabled: true, Order: 5},
		{ID: RankingPreferredScraper, Name: "Preferred Scraper", Enabled: false, Order: 6},
	}
}

// DefaultSettings returns sane defaults for a fresh install.
func DefaultSettings() Settings {
	sabnzbdEnabled := false
	return Settings{
		Server:        ServerSettings{Host: "0.0.0.0", Port: 7777, LANDiscoveryEnabled: true},
		Security:      SecuritySettings{EnforceProfilePins: false, ProfileUnlockTTLHours: DefaultProfileUnlockTTLHours},
		Usenet:        []UsenetSettings{},
		UsenetEngines: DefaultUsenetEngineSettings(),
		UsenetPool:    UsenetPoolSettings{LoadMode: UsenetLoadModeFill},
		Indexers:      []IndexerConfig{},
		TorrentScrapers: []TorrentScraperConfig{
			{Name: "Torrentio", Type: "torrentio", Enabled: true, Options: "sort=qualitysize|qualityfilter=480p,scr,cam"},
		},
		Metadata:  MetadataSettings{TVDBAPIKey: "", TMDBAPIKey: "", Language: []string{"eng"}, PrimaryLanguage: "eng", AllowAdultSearch: false},
		Cache:     CacheSettings{Directory: "cache", MetadataTTLHours: 24},
		WebDAV:    WebDAVSettings{Enabled: true, Prefix: "/webdav", Username: "novastream", Password: ""},
		Database:  DatabaseSettings{Path: "cache/queue.db"},
		Streaming: StreamingSettings{MaxDownloadWorkers: 15, MaxCacheSizeMB: 100, ServiceMode: StreamingServiceModeHybrid, ResolveFirstReadySource: true, SearchMode: SearchModeAccurate, DebridProviders: []DebridProviderSettings{}, UsenetResolutionTimeoutSec: 0, UsenetPreflightProbeSec: 5, IndexerTimeoutSec: 5, HealthCheckTimeoutSec: 15, MaxAlternateTitleSearches: 1, MaxDailyUsenetQueries: 5, ResolutionSettleWindowMs: 250, ResolutionEndRaceEarly: true},
		Import:    ImportSettings{QueueProcessingIntervalSeconds: 1, RarMaxWorkers: 40, RarMaxCacheSizeMB: 128, RarEnableMemoryPreload: false, RarMaxMemoryGB: 8, UsenetMaxConcurrentFileParsers: 16, UsenetParserShareDivisor: 4},
		SABnzbd:   SABnzbdSettings{Enabled: &sabnzbdEnabled, FallbackHost: "", FallbackAPIKey: ""},
		AltMount:  nil,
		Transmux:  TransmuxSettings{Enabled: true, FFmpegPath: "ffmpeg", FFprobePath: "ffprobe", HLSTempDirectory: "/tmp/novastream-hls", HardwareAcceleration: "auto", AvoidVideoTranscoding: true},
		Playback:  PlaybackSettings{PreferredPlayer: "native", PreferredAudioLanguage: "eng", PauseWhenAppInactive: false, UseLoadingScreen: false, SubtitleSize: 1.0, SubtitleUseCropDetectPosition: false, SubtitleColor: "#FFFFFF", SubtitleOpacity: 1.0, SubtitleBold: false, SubtitleOutlineEnabled: false, SubtitleOutlineColor: "#000000", SubtitleOutlineWeight: 0.35, SubtitleBackgroundEnabled: true, SubtitleBackgroundColor: "#000000", SubtitleBackgroundOpacity: 0.6, SeekForwardSeconds: 30, SeekBackwardSeconds: 10, DisablePrequeue: true, PrerollMode: "artwork", PrerollMediaScope: "all", StreamMigrationEnabled: true, CreditsDetectionEnabled: false, MatchFrameRate: false, LiveClosedCaptionExtraction: true, Thumbnails: PlaybackThumbnailSettings{Enabled: false, Workers: 1}},
		Live:      LiveSettings{Mode: "m3u", PlaylistURL: "", MaxStreams: 0, PlaylistCacheTTLHours: 24, EPG: EPGSettings{RefreshIntervalHours: 12, RetentionDays: 7}},
		Sports:    SportsSettings{EnabledLeagues: append([]string(nil), defaultEnabledLeagueIDs...)},
		HomeShelves: HomeShelvesSettings{
			Shelves:                      DefaultHomeShelfConfigs(),
			ExploreCardPosition:          ExploreCardPositionEnd,
			ItemCap:                      20,
			HomeShelfFocusModel:          "left",
			PopularOnServerWindowDays:    90,
			RecentlyWatchedCapPerProfile: 3,
			HomeShelfScale:               1.0,
			HomeHeroScale:                1.0,
		},
		Filtering: FilterSettings{
			MaxSizeMovieGB:                         0,                       // 0 means no limit
			MaxSizeEpisodeGB:                       0,                       // 0 means no limit
			HDRDVPolicy:                            HDRDVPolicyIncludeHDRDV, // "hdr_dv" = allow all content (no HDR/DV filtering)
			ServicePriority:                        StreamingServicePriorityNone,
			UnknownTrackPolicy:                     UnknownTrackPolicyNone,
			AdaptivePlaybackEnabled:                true,
			AdaptiveTargetBufferFactor:             0.7,
			RealDebridRestrictedTermsFilterEnabled: true,
		},
		AnimeFiltering: AnimeFilteringSettings{},
		JellyfinBridge: JellyfinBridgeSettings{
			Port:                    8096,
			ServerName:              "mediastorm",
			PlaybackInfoWaitSeconds: 20,
			UDPDiscovery:            true,
			QuickConnect:            true,
			CopyHEVC:                true,
			CopyHDR:                 true,
			CopyDolbyVision:         true,
			AvoidVideoTranscoding:   PreferenceInherit,
			ReleaseVersions:         15,
			DisableVideoTranscoding: TranscodingInherit,
			DisableAudioTranscoding: TranscodingInherit,
		},
		UI: UISettings{
			LoadingAnimationEnabled:                   true,
			NavigationTabVisibilityIncludesSystemTabs: true,
			NavigationTabVisibilityIncludesWatchlist:  true,
			NavigationTabVisibilityIncludesSports:     true,
		},
		Display: DisplaySettings{
			BadgeVisibility:                        []string{"watchProgress"},
			NavigationTabVisibility:                []string{"home", "watchlist", "search", "lists", "profiles", "settings"},
			WatchStateIconStyle:                    "colored",
			IncludeUnreleasedMoviesInLists:         true,
			IncludeUnreleasedShowsInLists:          true,
			IncludeUnreleasedMoviesInSearch:        true,
			IncludeUnreleasedShowsInSearch:         true,
			CleanPosters:                           true,
			AlwaysShowProfileSelector:              true,
			ShowStreamSourceInfo:                   true,
			EnableAnimations:                       true,
			EnableHeroArtPanning:                   true,
			EnableHeroArtRotation:                  true,
			DisableTVHomeCardDimming:               true,
			SimpleModeHomeShelves:                  DefaultSimpleModeHomeShelfIDs(),
			ShowSeriesBackdropForMissingEpisodeArt: true,
			BlurUnwatchedEpisodeThumbnails:         true,
			BlurUnwatchedEpisodeOverviews:          true,
			Appearance: AppearanceSettings{
				FontScale:    floatPtr(1.0),
				ButtonStyle:  "soft",
				ButtonRadius: "rounded",
			},
		},
		Subtitles: SubtitleSettings{
			OpenSubtitlesUsername: "",
			OpenSubtitlesPassword: "",
			SubDLAPIKey:           "",
			SubSourceAPIKey:       "",
			EnableTranslatedSubs:  true,
		},
		MDBList: MDBListSettings{
			APIKey:         "",
			Enabled:        false,
			EnabledRatings: []string{"imdb", "tomatoes", "audience"}, // Default to IMDB and Rotten Tomatoes
		},
		Trakt: TraktSettings{},
		Simkl: SimklSettings{},
		Scrob: ScrobSettings{},
		Plex:  PlexSettings{},
		Log: LogConfig{
			File:       "cache/logs/backend.log",
			Level:      "info",
			MaxSize:    50,   // 50 MB per file
			MaxBackups: 3,    // keep 3 old files
			MaxAge:     7,    // 7 days
			Compress:   true, // compress old files
		},
		ScheduledTasks: ScheduledTasksSettings{
			Tasks:                []ScheduledTask{},
			CheckIntervalSeconds: 60, // Check every 60 seconds
		},
		Network: NetworkSettings{
			HomeWifiSSID:     "",
			HomeBackendUrl:   "",
			RemoteBackendUrl: "",
		},
		QualityPresets: QualityPresetsSettings{AllowRequestOverride: true},
		Ranking: RankingSettings{
			Criteria: DefaultRankingCriteria(),
		},
		BackupRetention: BackupRetentionSettings{
			RetentionDays:  30, // Delete backups older than 30 days
			RetentionCount: 10, // Keep at most 10 backups
		},
	}
}

func DefaultUsenetEngineSettings() []UsenetEngineSettings {
	return []UsenetEngineSettings{
		{Name: "AltMount", Type: "altmount", Enabled: false, APIPath: "/sabnzbd/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
		{Name: "NZBDav", Type: "nzbdav", Enabled: false, APIPath: "/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
		{Name: "NZBDavEx", Type: "nzbdavex", Enabled: false, APIPath: "/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
		{Name: "Decypharr", Type: "decypharr", Enabled: false, APIPath: "/sabnzbd/api", PollIntervalSeconds: 2, TimeoutSeconds: 300},
	}
}

func backfillUsenetEngineDefaults(existing []UsenetEngineSettings) []UsenetEngineSettings {
	defaults := DefaultUsenetEngineSettings()
	if len(existing) == 0 {
		return defaults
	}
	seen := make(map[string]bool, len(existing))
	for i := range existing {
		key := strings.ToLower(strings.TrimSpace(existing[i].Type))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(existing[i].Name))
		}
		if key != "" {
			seen[key] = true
		}
		if strings.TrimSpace(existing[i].APIPath) == "" {
			if existing[i].Type == "" {
				existing[i].APIPath = "/api"
			} else if strings.EqualFold(strings.TrimSpace(existing[i].Type), "altmount") || strings.EqualFold(strings.TrimSpace(existing[i].Type), "decypharr") {
				existing[i].APIPath = "/sabnzbd/api"
			} else if strings.EqualFold(strings.TrimSpace(existing[i].Type), "mediastorm") {
				existing[i].APIPath = "/internal/usenet-engine/api"
			} else {
				existing[i].APIPath = "/api"
			}
		}
	}
	for _, def := range defaults {
		key := strings.ToLower(strings.TrimSpace(def.Type))
		if !seen[key] {
			existing = append(existing, def)
		}
	}
	return existing
}

// Manager loads and persists settings to a JSON file.
type Manager struct {
	path   string
	cache  settingsCache
	saveMu sync.Mutex // serialises Save/Update so writers never interleave
	// stealthLastGood is the last successfully loaded settings, used only to
	// keep stealth routing fail-closed when a later Load fails (see
	// StealthProxyForIndexer).
	stealthMu       sync.Mutex
	stealthLastGood *Settings
}

func NewManager(configPath string) *Manager {
	return &Manager{path: configPath}
}

// ConfigPath returns the settings file used by this manager.
func (m *Manager) ConfigPath() string {
	return m.path
}

// GetConfig returns the current configuration (for compatibility with altmount packages)
func (m *Manager) GetConfig() (*AltMountConfig, error) {
	settings, err := m.Load()
	if err != nil {
		return nil, err
	}

	return &AltMountConfig{
		RClone: RCloneConfig{
			Password: "",
			Salt:     "",
		},
		Streaming: StreamingConfig{
			MaxDownloadWorkers: settings.Streaming.MaxDownloadWorkers,
			MaxCacheSizeMB:     settings.Streaming.MaxCacheSizeMB,
		},
		Import: ImportConfig{
			QueueProcessingIntervalSeconds: settings.Import.QueueProcessingIntervalSeconds,
			RarMaxWorkers:                  settings.Import.RarMaxWorkers,
			RarMaxCacheSizeMB:              settings.Import.RarMaxCacheSizeMB,
			UsenetMaxConcurrentFileParsers: settings.Import.UsenetMaxConcurrentFileParsers,
			UsenetParserShareDivisor:       settings.Import.UsenetParserShareDivisor,
		},
		SABnzbd: SABnzbdConfig{
			Enabled:        settings.SABnzbd.Enabled,
			FallbackHost:   settings.SABnzbd.FallbackHost,
			FallbackAPIKey: settings.SABnzbd.FallbackAPIKey,
		},
		WebDAV: WebDAVConfig{
			Prefix:   settings.WebDAV.Prefix,
			User:     settings.WebDAV.Username,
			Password: settings.WebDAV.Password,
		},
	}, nil
}

// EnsureDir ensures parent directory exists.
func (m *Manager) EnsureDir() error {
	dir := filepath.Dir(m.path)
	if dir == "." || dir == "" {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}

// Load reads settings.json from disk or creates defaults if missing.
func (m *Manager) loadUncached() (Settings, error) {
	if m.path == "" {
		return Settings{}, errors.New("config path not set")
	}
	if _, err := os.Stat(m.path); errors.Is(err, fs.ErrNotExist) {
		// create with defaults
		defaults := DefaultSettings()
		if err := m.Save(defaults); err != nil {
			return Settings{}, err
		}
		return defaults, nil
	}
	f, err := os.Open(m.path)
	if err != nil {
		return Settings{}, err
	}
	defer f.Close()

	// First, try to decode into a raw map to check for old format
	var raw map[string]interface{}
	dec := json.NewDecoder(f)
	if err := dec.Decode(&raw); err != nil {
		return Settings{}, err
	}
	m.migrateDryRunDetailsRaw(raw)

	// Check if usenet is an object (old format) instead of array
	if usenetRaw, ok := raw["usenet"].(map[string]interface{}); ok {
		// Migrate old single usenet config to array format
		if host, _ := usenetRaw["host"].(string); strings.TrimSpace(host) != "" {
			// Convert to array format
			raw["usenet"] = []interface{}{usenetRaw}
			// Add Name field if not present
			if _, hasName := usenetRaw["name"]; !hasName {
				if arr, ok := raw["usenet"].([]interface{}); ok && len(arr) > 0 {
					if obj, ok := arr[0].(map[string]interface{}); ok {
						obj["name"] = "Primary"
					}
				}
			}
			// Add Enabled field if not present
			if _, hasEnabled := usenetRaw["enabled"]; !hasEnabled {
				if arr, ok := raw["usenet"].([]interface{}); ok && len(arr) > 0 {
					if obj, ok := arr[0].(map[string]interface{}); ok {
						obj["enabled"] = true
					}
				}
			}
		} else {
			// Empty config, convert to empty array
			raw["usenet"] = []interface{}{}
		}
	}

	// Ensure UI settings exist with sensible defaults
	if uiRaw, ok := raw["ui"]; ok {
		if uiMap, ok := uiRaw.(map[string]interface{}); ok {
			if _, has := uiMap["loadingAnimationEnabled"]; !has {
				uiMap["loadingAnimationEnabled"] = true
			}
		} else {
			raw["ui"] = map[string]interface{}{"loadingAnimationEnabled": true}
		}
	} else {
		raw["ui"] = map[string]interface{}{"loadingAnimationEnabled": true}
	}

	migrateLiveSourcesRaw(raw)
	migrateNavigationTabVisibilitySystemTabs(raw)
	migrateNavigationTabVisibilityWatchlist(raw)
	migrateNavigationTabVisibilitySports(raw)

	if metadataRaw, ok := raw["metadata"].(map[string]interface{}); ok {
		var migratedPrimary string
		switch lang := metadataRaw["language"].(type) {
		case string:
			trimmed := strings.TrimSpace(lang)
			if trimmed == "" {
				trimmed = "eng"
			}
			metadataRaw["language"] = []interface{}{trimmed}
			migratedPrimary = trimmed
		case []interface{}:
			normalized := make([]interface{}, 0, len(lang))
			seen := map[string]bool{}
			for _, item := range lang {
				value, ok := item.(string)
				if !ok {
					continue
				}
				value = strings.TrimSpace(value)
				if value == "" {
					continue
				}
				key := strings.ToLower(value)
				if seen[key] {
					continue
				}
				seen[key] = true
				normalized = append(normalized, value)
			}
			if len(normalized) == 0 {
				normalized = []interface{}{"eng"}
			}
			metadataRaw["language"] = normalized
			if first, ok := normalized[0].(string); ok {
				migratedPrimary = first
			}
		case nil:
			metadataRaw["language"] = []interface{}{"eng"}
			migratedPrimary = "eng"
		}
		if strings.TrimSpace(migratedPrimary) == "" {
			migratedPrimary = "eng"
		}
		if primary, ok := metadataRaw["primaryLanguage"].(string); !ok || strings.TrimSpace(primary) == "" {
			metadataRaw["primaryLanguage"] = migratedPrimary
		}
	} else {
		raw["metadata"] = map[string]interface{}{"language": []interface{}{"eng"}, "primaryLanguage": "eng"}
	}

	// Apply versioned migrations (settings field relocations)
	MigrateRawSettings(raw)

	// Migrate servicePriority from streaming to filtering (moved to Ranking & Filtering section)
	if streamingRaw, ok := raw["streaming"].(map[string]interface{}); ok {
		if servicePriority, hasPriority := streamingRaw["servicePriority"]; hasPriority {
			// Move it to filtering section
			if filteringRaw, ok := raw["filtering"].(map[string]interface{}); ok {
				if _, alreadySet := filteringRaw["servicePriority"]; !alreadySet {
					filteringRaw["servicePriority"] = servicePriority
				}
			} else {
				raw["filtering"] = map[string]interface{}{"servicePriority": servicePriority}
			}
			// Remove from streaming
			delete(streamingRaw, "servicePriority")
		}
	}

	// Backfill LAN discovery (default on) and security defaults for installs
	// that predate these fields. Explicitly stored values are preserved.
	if serverRaw, ok := raw["server"].(map[string]interface{}); ok {
		if _, has := serverRaw["lanDiscoveryEnabled"]; !has {
			serverRaw["lanDiscoveryEnabled"] = true
		}
	}
	if securityRaw, ok := raw["security"].(map[string]interface{}); ok {
		if _, has := securityRaw["profileUnlockTtlHours"]; !has {
			securityRaw["profileUnlockTtlHours"] = DefaultProfileUnlockTTLHours
		}
	} else {
		raw["security"] = map[string]interface{}{
			"enforceProfilePins":    false,
			"profileUnlockTtlHours": DefaultProfileUnlockTTLHours,
		}
	}

	// The bridge's autoAvoidVideoTranscoding boolean became the
	// avoidVideoTranscoding switch: on inherits the server-wide setting (on by
	// default, as the boolean was), off stays off.
	if bridgeRaw, ok := raw["jellyfinBridge"].(map[string]interface{}); ok {
		if _, has := bridgeRaw["avoidVideoTranscoding"]; !has {
			if old, ok := bridgeRaw["autoAvoidVideoTranscoding"].(bool); ok {
				bridgeRaw["avoidVideoTranscoding"] = string(PreferenceInherit)
				if !old {
					bridgeRaw["avoidVideoTranscoding"] = string(PreferenceOff)
				}
			}
		}
	}
	// Transmux.avoidVideoTranscoding defaults to on; settings saved before it
	// existed would otherwise read it as off.
	if transmuxRaw, ok := raw["transmux"].(map[string]interface{}); ok {
		if _, has := transmuxRaw["avoidVideoTranscoding"]; !has {
			transmuxRaw["avoidVideoTranscoding"] = true
		}
	} else if _, has := raw["transmux"]; !has {
		raw["transmux"] = map[string]interface{}{"avoidVideoTranscoding": true}
	}

	// Backfill Jellyfin bridge defaults for installs that predate the section;
	// toggles that default to on would otherwise read as off.
	bridgeDefaults := map[string]interface{}{
		"port":                    8096,
		"serverName":              "mediastorm",
		"playbackInfoWaitSeconds": 20,
		"udpDiscovery":            true,
		"quickConnect":            true,
		"copyHevc":                true,
		"copyHdr":                 true,
		"copyDolbyVision":         true,
		"avoidVideoTranscoding":   string(PreferenceInherit),
		"releaseVersions":         15,
	}
	if bridgeRaw, ok := raw["jellyfinBridge"].(map[string]interface{}); ok {
		for key, value := range bridgeDefaults {
			if _, has := bridgeRaw[key]; !has {
				bridgeRaw[key] = value
			}
		}
	} else {
		raw["jellyfinBridge"] = bridgeDefaults
	}

	// Backfill the search and resolution race policy defaults for installs that
	// predate these fields. Preserve any explicitly stored values.
	if streamingRaw, ok := raw["streaming"].(map[string]interface{}); ok {
		if _, has := streamingRaw["resolveFirstReadySource"]; !has {
			streamingRaw["resolveFirstReadySource"] = true
		}
		if _, has := streamingRaw["maxAlternateTitleSearches"]; !has {
			streamingRaw["maxAlternateTitleSearches"] = 1
		}
		if _, has := streamingRaw["resolutionSettleWindowMs"]; !has {
			streamingRaw["resolutionSettleWindowMs"] = 250
		}
		if _, has := streamingRaw["resolutionEndRaceEarly"]; !has {
			streamingRaw["resolutionEndRaceEarly"] = true
		}
	} else {
		raw["streaming"] = map[string]interface{}{
			"resolveFirstReadySource":   true,
			"searchMode":                string(SearchModeAccurate),
			"maxAlternateTitleSearches": 1,
			"resolutionSettleWindowMs":  250,
			"resolutionEndRaceEarly":    true,
		}
	}

	// Migrate excludeHdr (bool) to hdrDvPolicy (string enum)
	if filteringRaw, ok := raw["filtering"].(map[string]interface{}); ok {
		if _, exists := filteringRaw["realDebridRestrictedTermsFilterEnabled"]; !exists {
			filteringRaw["realDebridRestrictedTermsFilterEnabled"] = true
		}
		// Only migrate if hdrDvPolicy is not already set
		if _, hasPolicy := filteringRaw["hdrDvPolicy"]; !hasPolicy {
			if excludeHdr, hasExclude := filteringRaw["excludeHdr"]; hasExclude {
				if exclude, ok := excludeHdr.(bool); ok && exclude {
					// excludeHdr: true means exclude all HDR/DV content
					// This maps to NOT having any inclusion policy, but since we now
					// have inclusion policies, we'll need to handle this in the filtering logic
					// For backwards compatibility, we don't have a "exclude all HDR" option,
					// so we'll set it to "none" (no exclusion) and let the user reconfigure
					filteringRaw["hdrDvPolicy"] = "none"
				} else {
					// excludeHdr: false means include HDR content, map to "none" (no exclusion)
					filteringRaw["hdrDvPolicy"] = "none"
				}
				delete(filteringRaw, "excludeHdr")
			}
		}
	} else {
		raw["filtering"] = map[string]interface{}{
			"adaptivePlaybackEnabled":                true,
			"adaptiveTargetBufferFactor":             0.7,
			"realDebridRestrictedTermsFilterEnabled": true,
		}
	}

	// Migrate anime settings from filtering to animeFiltering
	if filteringRaw, ok := raw["filtering"].(map[string]interface{}); ok {
		if _, hasNew := raw["animeFiltering"]; !hasNew {
			animeFiltering := map[string]interface{}{}
			if v, ok := filteringRaw["animeLanguageEnabled"]; ok {
				animeFiltering["animeLanguageEnabled"] = v
				delete(filteringRaw, "animeLanguageEnabled")
			}
			if v, ok := filteringRaw["animePreferredLanguage"]; ok {
				animeFiltering["animePreferredLanguage"] = v
				delete(filteringRaw, "animePreferredLanguage")
			}
			if len(animeFiltering) > 0 {
				raw["animeFiltering"] = animeFiltering
			}
		}
	}

	// Backfill Display defaults that are true for existing configs.
	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if _, exists := displayMap["alwaysShowProfileSelector"]; !exists {
			displayMap["alwaysShowProfileSelector"] = true
		}
		if _, exists := displayMap["includeUnreleasedMoviesInLists"]; !exists {
			displayMap["includeUnreleasedMoviesInLists"] = true
		}
		if _, exists := displayMap["includeUnreleasedShowsInLists"]; !exists {
			displayMap["includeUnreleasedShowsInLists"] = true
		}
		if _, exists := displayMap["includeUnreleasedMoviesInSearch"]; !exists {
			displayMap["includeUnreleasedMoviesInSearch"] = true
		}
		if _, exists := displayMap["includeUnreleasedShowsInSearch"]; !exists {
			displayMap["includeUnreleasedShowsInSearch"] = true
		}
		if _, exists := displayMap["enableHeroArtPanning"]; !exists {
			displayMap["enableHeroArtPanning"] = true
		}
		if _, exists := displayMap["enableAnimations"]; !exists {
			displayMap["enableAnimations"] = true
		}
		if _, exists := displayMap["enableHeroArtRotation"]; !exists {
			displayMap["enableHeroArtRotation"] = true
		}
		if _, exists := displayMap["showStreamSourceInfo"]; !exists {
			displayMap["showStreamSourceInfo"] = true
		}
	} else {
		raw["display"] = map[string]interface{}{
			"alwaysShowProfileSelector":                    true,
			"includeUnreleasedMoviesInLists":               true,
			"includeUnreleasedShowsInLists":                true,
			"includeUnreleasedMoviesInSearch":              true,
			"includeUnreleasedShowsInSearch":               true,
			"enableAnimations":                             true,
			"enableHeroArtPanning":                         true,
			"enableHeroArtRotation":                        true,
			"showStreamSourceInfo":                         true,
			"disableTvHomeCardDimming":                     true,
			"showSeriesBackdropForMissingEpisodeArt":       true,
			"blurUnwatchedEpisodeThumbnails":               true,
			"blurUnwatchedEpisodeThumbnailsIncludeCurrent": false,
			"blurUnwatchedEpisodeOverviews":                true,
			"blurUnwatchedEpisodeOverviewsIncludeCurrent":  false,
		}
	}

	// Backfill subtitles.enableTranslatedSubs default (true) for existing configs.
	if subtitlesRaw, ok := raw["subtitles"]; ok {
		if subtitlesMap, ok := subtitlesRaw.(map[string]interface{}); ok {
			if _, exists := subtitlesMap["enableTranslatedSubs"]; !exists {
				subtitlesMap["enableTranslatedSubs"] = true
			}
		} else {
			raw["subtitles"] = map[string]interface{}{"enableTranslatedSubs": true}
		}
	} else {
		raw["subtitles"] = map[string]interface{}{"enableTranslatedSubs": true}
	}

	// Rename playback.creditsDetection to playback.creditsAutoSkip. The client now
	// uses credits detection only for automatic next-episode playback.
	if _, ok := raw["playback"].(map[string]interface{}); !ok {
		raw["playback"] = map[string]interface{}{}
	}
	if playbackRaw, ok := raw["playback"].(map[string]interface{}); ok {
		if _, exists := playbackRaw["prerollMode"]; !exists {
			playbackRaw["prerollMode"] = "artwork"
		}
		if metadataRaw, ok := raw["metadata"].(map[string]interface{}); ok {
			if _, alreadySet := playbackRaw["youtubeProxyUrl"]; !alreadySet {
				if proxyURL, hasLegacy := metadataRaw["youtubeProxyUrl"]; hasLegacy {
					playbackRaw["youtubeProxyUrl"] = proxyURL
				}
			}
			delete(metadataRaw, "youtubeProxyUrl")
		}
		if _, hasAutoSkip := playbackRaw["creditsAutoSkip"]; !hasAutoSkip {
			if legacyCreditsDetection, hasLegacy := playbackRaw["creditsDetection"]; hasLegacy {
				playbackRaw["creditsAutoSkip"] = legacyCreditsDetection
			}
		}
		if _, exists := playbackRaw["creditsDetectionEnabled"]; !exists {
			playbackRaw["creditsDetectionEnabled"] = false
		}
		if _, exists := playbackRaw["matchFrameRate"]; !exists {
			playbackRaw["matchFrameRate"] = false
		}
		if _, exists := playbackRaw["streamMigrationEnabled"]; !exists {
			playbackRaw["streamMigrationEnabled"] = true
		}
		if _, exists := playbackRaw["liveClosedCaptionExtraction"]; !exists {
			playbackRaw["liveClosedCaptionExtraction"] = true
		}
		if _, exists := playbackRaw["subtitleColor"]; !exists {
			playbackRaw["subtitleColor"] = "#FFFFFF"
		}
		if _, exists := playbackRaw["subtitleOpacity"]; !exists {
			playbackRaw["subtitleOpacity"] = 1.0
		}
		if _, exists := playbackRaw["subtitleOutlineEnabled"]; !exists {
			playbackRaw["subtitleOutlineEnabled"] = false
		}
		if _, exists := playbackRaw["subtitleOutlineColor"]; !exists {
			playbackRaw["subtitleOutlineColor"] = "#000000"
		}
		if _, exists := playbackRaw["subtitleOutlineWeight"]; !exists {
			playbackRaw["subtitleOutlineWeight"] = 0.35
		}
		if _, exists := playbackRaw["subtitleBackgroundEnabled"]; !exists {
			playbackRaw["subtitleBackgroundEnabled"] = true
		}
		if _, exists := playbackRaw["subtitleBackgroundColor"]; !exists {
			playbackRaw["subtitleBackgroundColor"] = "#000000"
		}
		if _, exists := playbackRaw["subtitleBackgroundOpacity"]; !exists {
			playbackRaw["subtitleBackgroundOpacity"] = 0.6
		}
		if _, exists := playbackRaw["subtitleUseCropDetectPosition"]; !exists {
			playbackRaw["subtitleUseCropDetectPosition"] = false
		}
		thumbnailsRaw, _ := playbackRaw["thumbnails"].(map[string]interface{})
		if thumbnailsRaw == nil {
			thumbnailsRaw = map[string]interface{}{}
			playbackRaw["thumbnails"] = thumbnailsRaw
		}
		if _, exists := thumbnailsRaw["enabled"]; !exists {
			thumbnailsRaw["enabled"] = false
		}
		if _, exists := thumbnailsRaw["workers"]; !exists {
			thumbnailsRaw["workers"] = 1
		}
		delete(playbackRaw, "creditsDetection")
	}

	// Re-encode and decode into Settings struct
	rawJSON, err := json.Marshal(raw)
	if err != nil {
		return Settings{}, err
	}

	var s Settings
	if err := json.Unmarshal(rawJSON, &s); err != nil {
		return Settings{}, err
	}

	// Backfill defaults for newly introduced settings when config predates them
	s.Metadata.NormalizeAISettings()
	s.Metadata.NormalizeLanguages()
	s.Playback.NormalizeAllowedTrackLanguages()
	s.Playback.NormalizePreroll()
	s.Sports.Normalize()

	if !s.Transmux.Enabled && strings.TrimSpace(s.Transmux.FFmpegPath) == "" && strings.TrimSpace(s.Transmux.FFprobePath) == "" {
		s.Transmux = TransmuxSettings{Enabled: true, FFmpegPath: "ffmpeg", FFprobePath: "ffprobe", HLSTempDirectory: "/tmp/novastream-hls", AvoidVideoTranscoding: s.Transmux.AvoidVideoTranscoding}
	} else {
		if strings.TrimSpace(s.Transmux.FFmpegPath) == "" {
			s.Transmux.FFmpegPath = "ffmpeg"
		}
		if strings.TrimSpace(s.Transmux.FFprobePath) == "" {
			s.Transmux.FFprobePath = "ffprobe"
		}
		if strings.TrimSpace(s.Transmux.HLSTempDirectory) == "" {
			s.Transmux.HLSTempDirectory = "/tmp/novastream-hls"
		}
	}

	if strings.TrimSpace(s.Playback.PreferredPlayer) == "" {
		s.Playback.PreferredPlayer = "native"
	}

	// Backfill SubtitleSize if not set (0 means unset since it's omitempty)
	if s.Playback.SubtitleSize == 0 {
		s.Playback.SubtitleSize = 1.0
	}
	if strings.TrimSpace(s.Playback.SubtitleColor) == "" {
		s.Playback.SubtitleColor = "#FFFFFF"
	}
	if strings.TrimSpace(s.Playback.SubtitleOutlineColor) == "" {
		s.Playback.SubtitleOutlineColor = "#000000"
	}
	if strings.TrimSpace(s.Playback.SubtitleBackgroundColor) == "" {
		s.Playback.SubtitleBackgroundColor = "#000000"
	}

	// Backfill seek times if not set (0 means unset)
	if s.Playback.SeekForwardSeconds == 0 {
		s.Playback.SeekForwardSeconds = 30
	}
	if s.Playback.SeekBackwardSeconds == 0 {
		s.Playback.SeekBackwardSeconds = 10
	}
	if s.Playback.Thumbnails.Workers < 1 {
		s.Playback.Thumbnails.Workers = 1
	}

	// Backfill WebDAV settings
	if strings.TrimSpace(s.WebDAV.Prefix) == "" {
		s.WebDAV.Prefix = "/webdav"
	}
	if strings.TrimSpace(s.WebDAV.Username) == "" {
		s.WebDAV.Username = "novastream"
	}

	// Backfill Database settings
	if strings.TrimSpace(s.Database.Path) == "" {
		s.Database.Path = "cache/queue.db"
	}

	// Backfill Streaming settings
	if s.Streaming.MaxDownloadWorkers == 0 {
		s.Streaming.MaxDownloadWorkers = 15
	}
	if s.Streaming.MaxCacheSizeMB == 0 {
		s.Streaming.MaxCacheSizeMB = 100
	}
	if s.Streaming.ServiceMode == "" {
		s.Streaming.ServiceMode = StreamingServiceModeHybrid
	}
	// Backfill ServicePriority if not set
	if s.Filtering.ServicePriority == "" {
		s.Filtering.ServicePriority = StreamingServicePriorityNone
	}
	// Backfill SearchMode if not set. The field is currently persisted for
	// compatibility but is not consumed by the search implementation.
	if s.Streaming.SearchMode == "" {
		s.Streaming.SearchMode = SearchModeAccurate
	}
	if len(s.Streaming.DebridProviders) == 0 {
		s.Streaming.DebridProviders = []DebridProviderSettings{
			{Name: "Real Debrid", Provider: "realdebrid"},
			{Name: "Torbox", Provider: "torbox"},
			{Name: "AllDebrid", Provider: "alldebrid"},
			{Name: "Debrid-Link", Provider: "debridlink"},
			{Name: "Premiumize", Provider: "premiumize"},
		}
	}
	// Backfill IndexerTimeoutSec if not set (0 means use default of 5 seconds)
	if s.Streaming.IndexerTimeoutSec <= 0 {
		s.Streaming.IndexerTimeoutSec = 5
	}
	// Backfill HealthCheckTimeoutSec if not set (0 means use the existing 15 second client default)
	if s.Streaming.HealthCheckTimeoutSec <= 0 {
		s.Streaming.HealthCheckTimeoutSec = 15
	}
	// Backfill UsenetPreflightProbeSec if not set (0 means use the 5 second default)
	if s.Streaming.UsenetPreflightProbeSec <= 0 {
		s.Streaming.UsenetPreflightProbeSec = 5
	}
	// Normalize the legacy -1 sentinel to the single supported "no grace"
	// representation. Missing child defaults are injected at the raw-map layer;
	// explicit zero/false values remain unchanged.
	if s.Streaming.ResolutionSettleWindowMs < 0 {
		s.Streaming.ResolutionSettleWindowMs = 0
	}

	// Backfill Import settings
	if s.Import.QueueProcessingIntervalSeconds == 0 {
		s.Import.QueueProcessingIntervalSeconds = 1
	}
	if s.Import.RarMaxWorkers == 0 {
		s.Import.RarMaxWorkers = 40
	}
	if s.Import.RarMaxCacheSizeMB == 0 {
		s.Import.RarMaxCacheSizeMB = 128
	}
	if s.Import.RarMaxMemoryGB == 0 {
		s.Import.RarMaxMemoryGB = 8
	}
	if s.Import.UsenetMaxConcurrentFileParsers == 0 {
		s.Import.UsenetMaxConcurrentFileParsers = 16
	}
	if s.Import.UsenetParserShareDivisor == 0 {
		s.Import.UsenetParserShareDivisor = 4
	}

	// Backfill SABnzbd settings
	if s.SABnzbd.Enabled == nil {
		sabnzbdEnabled := false
		s.SABnzbd.Enabled = &sabnzbdEnabled
	}
	s.UsenetEngines = normalizeEnabledUsenetEngines(backfillUsenetEngineDefaults(s.UsenetEngines))
	if strings.EqualFold(strings.TrimSpace(s.UsenetPool.LoadMode), UsenetLoadModeBalanced) {
		s.UsenetPool.LoadMode = UsenetLoadModeBalanced
	} else {
		s.UsenetPool.LoadMode = UsenetLoadModeFill
	}

	// Backfill Live settings
	if s.Live.PlaylistCacheTTLHours == 0 {
		s.Live.PlaylistCacheTTLHours = 24
	}
	if s.Live.MaxStreams < 0 {
		s.Live.MaxStreams = 0
	}
	// Backfill Mode to "m3u" for backward compatibility
	if s.Live.Mode == "" {
		s.Live.Mode = "m3u"
	}
	// Backfill EPG settings
	if s.Live.EPG.RefreshIntervalHours == 0 {
		s.Live.EPG.RefreshIntervalHours = 12
	}
	if s.Live.EPG.RetentionDays == 0 {
		s.Live.EPG.RetentionDays = 7
	}

	// Backfill Indexers: migrate torznab to newznab (usenet indexers use newznab)
	for i := range s.Indexers {
		if strings.ToLower(s.Indexers[i].Type) == "torznab" {
			s.Indexers[i].Type = "newznab"
		}
	}

	// Backfill TorrentScrapers if empty
	if len(s.TorrentScrapers) == 0 {
		s.TorrentScrapers = []TorrentScraperConfig{
			{Name: "Torrentio", Type: "torrentio", Enabled: true, Options: "sort=qualitysize|qualityfilter=480p,scr,cam"},
		}
	}

	// Backfill HomeShelves and add newly introduced built-in shelves.
	if shelves, changed := EnsureDefaultHomeShelves(s.HomeShelves.Shelves); changed {
		s.HomeShelves.Shelves = shelves
	}
	MigrateLibraryShelfConfigs(s.HomeShelves.Shelves)

	// Backfill shelf type for mdblist shelves missing the type field (legacy data)
	for i := range s.HomeShelves.Shelves {
		if s.HomeShelves.Shelves[i].Type == "" && strings.HasPrefix(s.HomeShelves.Shelves[i].ID, "mdblist-") {
			s.HomeShelves.Shelves[i].Type = "mdblist"
		}
	}

	// Migrate trending shelves to hideUnreleased=false (curated lists handle this now)
	for i := range s.HomeShelves.Shelves {
		id := s.HomeShelves.Shelves[i].ID
		if id == "trending-movies" || id == "trending-tv" {
			s.HomeShelves.Shelves[i].HideUnreleased = false
		}
	}

	// Preserve the legacy default for existing settings files that predate this field.
	if s.HomeShelves.ExploreCardPosition == "" {
		s.HomeShelves.ExploreCardPosition = ExploreCardPositionFront
	}

	// Backfill ItemCap if empty or invalid (default to 20)
	if s.HomeShelves.ItemCap <= 0 {
		s.HomeShelves.ItemCap = 20
	}
	if s.HomeShelves.HomeShelfFocusModel != "center" && s.HomeShelves.HomeShelfFocusModel != "right" {
		s.HomeShelves.HomeShelfFocusModel = "left"
	}
	if s.HomeShelves.PopularOnServerWindowDays < 7 || s.HomeShelves.PopularOnServerWindowDays > 365 {
		s.HomeShelves.PopularOnServerWindowDays = 90
	}
	if s.HomeShelves.RecentlyWatchedCapPerProfile < 1 || s.HomeShelves.RecentlyWatchedCapPerProfile > 20 {
		s.HomeShelves.RecentlyWatchedCapPerProfile = 3
	}
	if s.HomeShelves.HomeShelfScale <= 0 {
		s.HomeShelves.HomeShelfScale = 1.0
	} else if s.HomeShelves.HomeShelfScale < 0.5 {
		s.HomeShelves.HomeShelfScale = 0.5
	} else if s.HomeShelves.HomeShelfScale > 1.0 {
		s.HomeShelves.HomeShelfScale = 1.0
	}
	if s.HomeShelves.HomeHeroScale <= 0 {
		s.HomeShelves.HomeHeroScale = 1.0
	} else if s.HomeShelves.HomeHeroScale < 0.5 {
		s.HomeShelves.HomeHeroScale = 0.5
	} else if s.HomeShelves.HomeHeroScale > 1.0 {
		s.HomeShelves.HomeHeroScale = 1.0
	}

	// Backfill Filtering settings
	if !isValidUnknownTrackPolicy(s.Filtering.UnknownTrackPolicy) {
		s.Filtering.UnknownTrackPolicy = UnknownTrackPolicyNone
	}

	// Backfill Ranking criteria: add any new criteria that were introduced after the user saved settings
	if len(s.Ranking.Criteria) > 0 {
		existing := make(map[RankingCriterionID]struct{}, len(s.Ranking.Criteria))
		for _, c := range s.Ranking.Criteria {
			existing[c.ID] = struct{}{}
		}
		for _, def := range DefaultRankingCriteria() {
			if _, ok := existing[def.ID]; !ok {
				// Insert at default order, shifting existing criteria down if needed
				for i := range s.Ranking.Criteria {
					if s.Ranking.Criteria[i].Order >= def.Order {
						s.Ranking.Criteria[i].Order++
					}
				}
				s.Ranking.Criteria = append(s.Ranking.Criteria, def)
			}
		}
	}

	// Backfill Display settings
	if len(s.Display.BadgeVisibility) == 0 {
		s.Display.BadgeVisibility = []string{"watchProgress"}
	}
	if len(s.Display.NavigationTabVisibility) == 0 {
		s.Display.NavigationTabVisibility = []string{"home", "watchlist", "search", "lists", "profiles", "settings"}
	}
	if s.Display.WatchStateIconStyle == "" {
		s.Display.WatchStateIconStyle = "colored"
	}
	if len(s.Display.SimpleModeHomeShelves) == 0 {
		s.Display.SimpleModeHomeShelves = DefaultSimpleModeHomeShelfIDs()
	}
	s.Display.CleanPosters = true

	// Backfill Log settings
	if strings.TrimSpace(s.Log.File) == "" {
		s.Log.File = "cache/logs/backend.log"
	}
	if s.Log.MaxSize == 0 {
		s.Log.MaxSize = 50
	}
	if s.Log.MaxBackups == 0 {
		s.Log.MaxBackups = 3
	}
	if s.Log.MaxAge == 0 {
		s.Log.MaxAge = 7
	}

	// Backfill ScheduledTasks settings
	if s.ScheduledTasks.CheckIntervalSeconds == 0 {
		s.ScheduledTasks.CheckIntervalSeconds = 60
	}
	if s.ScheduledTasks.Tasks == nil {
		s.ScheduledTasks.Tasks = []ScheduledTask{}
	}
	// Note: Auto-creation of EPG and playlist refresh tasks is handled in
	// handlers/settings.go PutSettings() when features are enabled, not here.
	// This prevents tasks from being recreated after user manually deletes them.

	// Backfill Ranking settings
	if len(s.Ranking.Criteria) == 0 {
		s.Ranking.Criteria = DefaultRankingCriteria()
	}

	// Legacy AltMount configuration is ignored going forward.
	s.AltMount = nil

	// Migrate legacy Trakt settings to new Accounts array
	if s.Trakt.ClientID != "" && len(s.Trakt.Accounts) == 0 {
		// Generate a deterministic ID for the migrated account
		migratedAccount := TraktAccount{
			ID:                "migrated-default",
			Name:              s.Trakt.Username,
			ClientID:          s.Trakt.ClientID,
			ClientSecret:      s.Trakt.ClientSecret,
			AccessToken:       s.Trakt.AccessToken,
			RefreshToken:      s.Trakt.RefreshToken,
			ExpiresAt:         s.Trakt.ExpiresAt,
			Username:          s.Trakt.Username,
			ScrobblingEnabled: s.Trakt.ScrobblingEnabled,
		}
		if migratedAccount.Name == "" {
			migratedAccount.Name = "Default Trakt Account"
		}
		s.Trakt.Accounts = []TraktAccount{migratedAccount}
		// Clear legacy fields after migration
		s.Trakt.ClientID = ""
		s.Trakt.ClientSecret = ""
		s.Trakt.AccessToken = ""
		s.Trakt.RefreshToken = ""
		s.Trakt.ExpiresAt = 0
		s.Trakt.Username = ""
		s.Trakt.ScrobblingEnabled = false
	}

	// Ensure the global MDBList API key (used for ratings) is available as an account
	// so it can be linked to profiles for scrobbling without re-entering it.
	if s.MDBList.APIKey != "" {
		keyExists := false
		for _, acc := range s.MDBList.Accounts {
			if acc.APIKey == s.MDBList.APIKey {
				keyExists = true
				break
			}
		}
		if !keyExists {
			s.MDBList.Accounts = append(s.MDBList.Accounts, MDBListAccount{
				ID:     "ratings-key",
				Name:   "MDBList (Ratings Key)",
				APIKey: s.MDBList.APIKey,
			})
		}
	}

	return s, nil
}

func migrateLiveSourcesRaw(raw map[string]interface{}) {
	liveRaw, ok := raw["live"].(map[string]interface{})
	if !ok {
		return
	}

	sources, hasSources := liveRaw["sources"].([]interface{})
	if !hasSources || len(sources) == 0 {
		if legacySources, ok := liveRaw["playlistSources"].([]interface{}); ok && len(legacySources) > 0 {
			sources = legacySources
		} else if liveHasLegacySourceConfig(liveRaw) {
			sources = []interface{}{map[string]interface{}{}}
		}
		if len(sources) > 0 {
			liveRaw["sources"] = sources
		}
	}
	if len(sources) == 0 {
		return
	}

	first, ok := sources[0].(map[string]interface{})
	if !ok {
		return
	}
	if _, ok := first["name"]; !ok {
		first["name"] = "Default"
	}
	if _, ok := first["enabled"]; !ok {
		first["enabled"] = true
	}

	copyIfMissing := func(key string) {
		if _, exists := first[key]; exists {
			return
		}
		if value, exists := liveRaw[key]; exists {
			first[key] = value
		}
	}

	for _, key := range []string{
		"mode",
		"playlistUrl",
		"manifestUrl",
		"proxyUrl",
		"xtreamHost",
		"xtreamUsername",
		"xtreamPassword",
		"maxStreams",
		"playlistCacheTtlHours",
		"probeSizeMb",
		"analyzeDurationSec",
		"lowLatency",
		"streamFormat",
		"filtering",
		"epg",
	} {
		copyIfMissing(key)
	}
}

func migrateNavigationTabVisibilitySystemTabs(raw map[string]interface{}) {
	uiMap, ok := raw["ui"].(map[string]interface{})
	if !ok {
		uiMap = map[string]interface{}{"loadingAnimationEnabled": true}
		raw["ui"] = uiMap
	}
	if migrated, _ := uiMap["navigationTabVisibilityIncludesSystemTabs"].(bool); migrated {
		return
	}

	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if tabs, ok := displayMap["navigationTabVisibility"].([]interface{}); ok && len(tabs) > 0 {
			existing := make(map[string]struct{}, len(tabs))
			for _, tab := range tabs {
				if key, ok := tab.(string); ok {
					existing[key] = struct{}{}
				}
			}
			for _, key := range []string{"settings", "admin"} {
				if _, ok := existing[key]; !ok {
					tabs = append(tabs, key)
				}
			}
			displayMap["navigationTabVisibility"] = tabs
		}
	}

	uiMap["navigationTabVisibilityIncludesSystemTabs"] = true
}

func migrateNavigationTabVisibilityWatchlist(raw map[string]interface{}) {
	uiMap, ok := raw["ui"].(map[string]interface{})
	if !ok {
		uiMap = map[string]interface{}{"loadingAnimationEnabled": true}
		raw["ui"] = uiMap
	}
	if migrated, _ := uiMap["navigationTabVisibilityIncludesWatchlist"].(bool); migrated {
		return
	}

	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if tabs, ok := displayMap["navigationTabVisibility"].([]interface{}); ok && len(tabs) > 0 {
			hasWatchlist := false
			for _, tab := range tabs {
				if key, ok := tab.(string); ok && key == "watchlist" {
					hasWatchlist = true
					break
				}
			}
			if !hasWatchlist {
				tabs = append(tabs, "watchlist")
				displayMap["navigationTabVisibility"] = tabs
			}
		}
	}

	uiMap["navigationTabVisibilityIncludesWatchlist"] = true
}

func migrateNavigationTabVisibilitySports(raw map[string]interface{}) {
	uiMap, ok := raw["ui"].(map[string]interface{})
	if !ok {
		uiMap = map[string]interface{}{"loadingAnimationEnabled": true}
		raw["ui"] = uiMap
	}
	if migrated, _ := uiMap["navigationTabVisibilityIncludesSports"].(bool); migrated {
		return
	}

	if displayMap, ok := raw["display"].(map[string]interface{}); ok {
		if tabs, ok := displayMap["navigationTabVisibility"].([]interface{}); ok && len(tabs) > 0 {
			hasSports := false
			for _, tab := range tabs {
				if key, ok := tab.(string); ok && key == "sports" {
					hasSports = true
					break
				}
			}
			if !hasSports {
				tabs = append(tabs, "sports")
				displayMap["navigationTabVisibility"] = tabs
			}
		}
	}

	uiMap["navigationTabVisibilityIncludesSports"] = true
}

func liveHasLegacySourceConfig(liveRaw map[string]interface{}) bool {
	for _, key := range []string{
		"playlistUrl",
		"proxyUrl",
		"xtreamHost",
		"xtreamUsername",
		"xtreamPassword",
		"maxStreams",
		"playlistCacheTtlHours",
		"probeSizeMb",
		"analyzeDurationSec",
		"lowLatency",
		"streamFormat",
		"filtering",
		"epg",
	} {
		if value, exists := liveRaw[key]; exists && !isZeroRawValue(value) {
			return true
		}
	}
	return false
}

func isZeroRawValue(value interface{}) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case float64:
		return v == 0
	case bool:
		return !v
	case []interface{}:
		return len(v) == 0
	case map[string]interface{}:
		return len(v) == 0
	default:
		return false
	}
}

// Save writes the provided settings to disk atomically.
func (m *Manager) Save(s Settings) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	return m.saveLocked(s)
}

// ErrNoChange can be returned from an Update callback to skip the save
// without reporting an error (the callback found nothing to change).
var ErrNoChange = errors.New("config: no change")

// Update loads the current settings, applies fn and saves the result while
// holding the save lock, so concurrent read-modify-write callers cannot lose
// each other's changes. If fn returns an error nothing is written; ErrNoChange
// skips the write and Update returns nil.
//
// fn must not call back into the Manager (Load, Save or Update): the save lock
// is held and Save/Update would deadlock.
func (m *Manager) Update(fn func(*Settings) error) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	// Load would create a missing settings file through Save, which takes
	// saveMu again; write the defaults here while the lock is already held.
	if m.path != "" {
		if _, err := os.Stat(m.path); errors.Is(err, fs.ErrNotExist) {
			if err := m.saveLocked(DefaultSettings()); err != nil {
				return err
			}
		}
	}
	s, err := m.Load()
	if err != nil {
		return err
	}
	if err := fn(&s); err != nil {
		if errors.Is(err, ErrNoChange) {
			return nil
		}
		return err
	}
	return m.saveLocked(s)
}

func (m *Manager) saveLocked(s Settings) error {
	if m.path == "" {
		return errors.New("config path not set")
	}
	s.Metadata.NormalizeAISettings()
	s.Metadata.NormalizeLanguages()
	s.Playback.NormalizeAllowedTrackLanguages()
	s.Playback.NormalizePreroll()
	s.Sports.Normalize()
	s.ClientUI.Normalize()
	if s.Security.ProfileUnlockTTLHours < 0 {
		s.Security.ProfileUnlockTTLHours = 0
	}
	if err := s.Server.NormalizeAllowedPrivateMediaOrigins(); err != nil {
		return err
	}
	if err := s.Server.NormalizeExternalBackendURL(); err != nil {
		return err
	}
	s.UsenetEngines = normalizeEnabledUsenetEngines(s.UsenetEngines)
	if s.Playback.Thumbnails.Workers < 1 {
		s.Playback.Thumbnails.Workers = 1
	}
	if err := m.EnsureDir(); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(m.path), filepath.Base(m.path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// CreateTemp creates the file 0600; keep the existing file's mode.
	mode := os.FileMode(0o644)
	if info, err := os.Stat(m.path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, m.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	m.cache.invalidate()
	return nil
}
