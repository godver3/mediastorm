package handlers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
	"novastream/internal/auth"
	"novastream/internal/httpheaders"
	"novastream/internal/importer"
	"novastream/internal/netproxy"
	"novastream/internal/parentauth"
	internalpool "novastream/internal/pool"
	"novastream/internal/profileaccess"
	"novastream/internal/requestsecurity"
	"novastream/internal/runtimepaths"
	"novastream/internal/stealthproxy"
	internalusenet "novastream/internal/usenet"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"novastream/internal/urlredact"
	"novastream/models"
	"novastream/services/accounts"
	"novastream/services/calendar"
	"novastream/services/debrid"
	"novastream/services/diagnostics"
	"novastream/services/history"
	"novastream/services/indexer"
	"novastream/services/invitations"
	"novastream/services/libraryaccess"
	"novastream/services/localmedia"
	"novastream/services/metadata"
	"novastream/services/notifications"
	"novastream/services/plex"
	"novastream/services/remoteaccess"
	"novastream/services/remotemedia"
	"novastream/services/sessions"
	"novastream/services/simkl"
	"novastream/services/trakt"
	"novastream/services/usenetengine"
	user_settings "novastream/services/user_settings"
	"novastream/services/users"
	"novastream/services/watchlist"
	resultfilter "novastream/utils/filter"
)

//go:embed admin_templates/*
var adminTemplates embed.FS

//go:embed testdata/big-buck-bunny.nzb
var bigBuckBunnyTestNZB []byte

const (
	adminSessionCookieName         = "strmr_admin_session"
	adminSessionDuration           = 24 * time.Hour
	adminSessionDurationRememberMe = 30 * 24 * time.Hour // 30 days
	adminSessionsDir               = "cache/sessions"
	adminSessionsFile              = "cache/sessions/admin.json"
)

// sessionContextKey is used to store session in request context
type adminSessionContextKey struct{}

// adminSessionFromContext retrieves the session from request context
func adminSessionFromContext(ctx context.Context) *models.Session {
	if session, ok := ctx.Value(adminSessionContextKey{}).(*models.Session); ok {
		return session
	}
	return nil
}

// adminSessionStore manages admin session tokens with file persistence
type adminSessionStore struct {
	mu       sync.RWMutex
	sessions map[string]time.Time // token -> expiry
}

var adminSessions = &adminSessionStore{
	sessions: make(map[string]time.Time),
}

func init() {
	adminSessions.load()
}

// sessionData is the JSON structure for persisted sessions
type sessionData struct {
	Token  string    `json:"token"`
	Expiry time.Time `json:"expiry"`
}

func (s *adminSessionStore) load() {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(adminSessionsFile)
	if err != nil {
		// File doesn't exist yet, that's fine
		return
	}

	var sessions []sessionData
	if err := json.Unmarshal(data, &sessions); err != nil {
		log.Printf("[admin-session] failed to parse sessions file: %v", err)
		return
	}

	now := time.Now()
	loaded := 0
	for _, sess := range sessions {
		if sess.Expiry.After(now) {
			s.sessions[sess.Token] = sess.Expiry
			loaded++
		}
	}
	if loaded > 0 {
		log.Printf("[admin-session] loaded %d valid sessions from disk", loaded)
	}
}

func (s *adminSessionStore) save() {
	// Ensure directory exists
	if err := os.MkdirAll(adminSessionsDir, 0700); err != nil {
		log.Printf("[admin-session] failed to create sessions directory: %v", err)
		return
	}

	s.mu.RLock()
	var sessions []sessionData
	now := time.Now()
	for token, expiry := range s.sessions {
		if expiry.After(now) {
			sessions = append(sessions, sessionData{Token: token, Expiry: expiry})
		}
	}
	s.mu.RUnlock()

	data, err := json.Marshal(sessions)
	if err != nil {
		log.Printf("[admin-session] failed to marshal sessions: %v", err)
		return
	}

	if err := os.WriteFile(adminSessionsFile, data, 0600); err != nil {
		log.Printf("[admin-session] failed to write sessions file: %v", err)
	}
}

func (s *adminSessionStore) create(duration time.Duration) string {
	s.mu.Lock()

	// Generate random token
	b := make([]byte, 32)
	rand.Read(b)
	token := hex.EncodeToString(b)

	s.sessions[token] = time.Now().Add(duration)

	// Cleanup expired sessions
	now := time.Now()
	for t, exp := range s.sessions {
		if exp.Before(now) {
			delete(s.sessions, t)
		}
	}

	s.mu.Unlock()
	s.save()

	return token
}

func (s *adminSessionStore) validate(token string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	exp, ok := s.sessions[token]
	if !ok {
		return false
	}
	return exp.After(time.Now())
}

func (s *adminSessionStore) revoke(token string) {
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
	s.save()
}

// SettingsGroups defines the order and labels for settings groups
var SettingsGroups = []map[string]string{
	{"id": "providers", "label": "Streaming Setup"},
	{"id": "searchFiltering", "label": "Playback & Results"},
	{"id": "experience", "label": "Home & Appearance"},
	{"id": "services", "label": "Content & Integrations"},
	{"id": "server", "label": "Server & Network"},
}

// SettingsSchema defines the schema for dynamic form generation
var SettingsSchema = map[string]interface{}{
	"server": map[string]interface{}{
		"label":       "Server Address",
		"icon":        "server",
		"group":       "server",
		"order":       0,
		"description": "These values control where mediastorm listens for connections. Address changes take effect after a container restart.",
		"fields": map[string]interface{}{
			"host":     map[string]interface{}{"type": "text", "label": "Host", "description": "Server bind address (leave empty to bind all interfaces)", "order": 0},
			"port":     map[string]interface{}{"type": "number", "label": "Port", "description": "Server port (default: 7777)", "order": 1},
			"basePath": map[string]interface{}{"type": "text", "label": "Base Path", "description": "URL path prefix for reverse proxy (e.g. /mediastorm). Requires restart.", "placeholder": "/mediastorm", "order": 2},
			"externalBackendUrl": map[string]interface{}{
				"type":        "text",
				"label":       "External Backend URL",
				"description": "Publicly reachable backend URL used in external Watch Together invitations. Required only for external guest access; include the configured base path. A trailing /api is accepted.",
				"placeholder": "https://watch.example.com/mediastorm/api",
				"globalOnly":  true,
				"requiredFor": "External Watch Together access",
				"order":       3,
			},
			"allowedPrivateMediaOrigins": map[string]interface{}{
				"type":        "tags",
				"label":       "Allowed Private Media Origins (Advanced)",
				"description": "Allow server-side playback requests to specific private or loopback media origins, for example http://localhost:8080. Add only origins you trust; paths and query parameters are ignored.",
				"order":       4,
			},
			"lanDiscoveryEnabled": map[string]interface{}{
				"type":        "boolean",
				"label":       "Advertise on Local Network (Bonjour/mDNS)",
				"description": "Lets apps on the same network find this server automatically (_mediastorm._tcp). Docker installs need host networking (network_mode: host) for discovery to reach the LAN; on a bridge network the advertisement stays inside the container network. Takes effect after a restart.",
				"globalOnly":  true,
				"order":       5,
			},
			"lanDiscoveryName": map[string]interface{}{
				"type":        "text",
				"label":       "Local Network Name",
				"description": "Name shown to apps that discover this server on the local network. Leave blank to use the host name. Takes effect after a restart.",
				"placeholder": "Living Room Server",
				"globalOnly":  true,
				"order":       6,
			},
		},
	},
	"security": map[string]interface{}{
		"label":       "Profile PIN Security",
		"icon":        "lock",
		"group":       "server",
		"order":       2,
		"description": "Profile PINs are checked by the apps. Turning on server enforcement makes the server itself refuse requests for a PIN-protected profile until that profile has been unlocked with its PIN on the requesting device.",
		"fields": map[string]interface{}{
			"enforceProfilePins": map[string]interface{}{
				"type":        "boolean",
				"label":       "Enforce Profile PINs on the Server",
				"description": "Update every app first. Older app versions and the browser player do not send the profile unlock and will be refused for PIN-protected profiles (403 profile_locked) while this is on. The admin and account web pages are not affected. Leave off until all of your devices run an updated app.",
				"globalOnly":  true,
				"order":       0,
			},
			"profileUnlockTtlHours": map[string]interface{}{
				"type":        "number",
				"label":       "Unlock Duration (hours)",
				"description": "How long a profile stays unlocked on a device after its PIN is entered (default: 12). Use 0 to keep it unlocked until that device signs out. Changing a profile's PIN locks it again everywhere.",
				"min":         0,
				"max":         8760,
				"step":        1,
				"globalOnly":  true,
				"order":       1,
			},
		},
	},
	"network": map[string]interface{}{
		"label": "Home & Away Addresses",
		"icon":  "wifi",
		"group": "server",
		"order": 1,
		"fields": map[string]interface{}{
			"homeWifiSSID": map[string]interface{}{
				"type":        "text",
				"label":       "Home WiFi Name",
				"description": "WiFi network name (SSID) to detect for home network. When connected, app uses Home URL. The native iOS and Android apps accept several names separated by commas.",
				"placeholder": "MyHomeWiFi",
				"order":       0,
			},
			"homeBackendUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Home Backend URL",
				"description": "Backend URL to use when connected to home WiFi (e.g., http://192.168.1.100:7777/api)",
				"placeholder": "http://192.168.1.100:7777/api",
				"order":       1,
			},
			"remoteBackendUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Remote Backend URL",
				"description": "Backend URL to use when on mobile data or other networks (e.g., https://myserver.example.com:7777/api)",
				"placeholder": "https://myserver.example.com:7777/api",
				"order":       2,
			},
		},
	},
	"streaming": map[string]interface{}{
		"label": "How Streams Are Found",
		"icon":  "search",
		"group": "searchFiltering",
		"order": 0,
		"fields": map[string]interface{}{
			"maxDownloadWorkers": map[string]interface{}{"type": "number", "label": "Max Download Workers", "description": "Maximum concurrent download workers", "hidden": true},
			"maxCacheSizeMB":     map[string]interface{}{"type": "number", "label": "Max Cache Size (MB)", "description": "Maximum cache size in megabytes", "hidden": true},
			"serviceMode":        map[string]interface{}{"type": "select", "label": "Service Mode", "options": []string{"usenet", "debrid", "hybrid"}, "description": "Streaming service mode"},
			"resolveFirstReadySource": map[string]interface{}{
				"type":        "boolean",
				"label":       "Resolve candidates early",
				"description": "Off resolves the combined, globally ranked candidates one at a time. On starts a concurrent resolution race as soon as either Usenet or debrid search finishes, reducing startup time at the cost of strict ranked selection.",
				"globalOnly":  true,
				"order":       1,
			},
			"searchMode": map[string]interface{}{"type": "select", "label": "Search Mode", "hidden": true},
			"usenetResolutionTimeoutSec": map[string]interface{}{
				"type":        "number",
				"label":       "Usenet Resolution Timeout (seconds)",
				"description": "Maximum time to wait for usenet content resolution (0 = no limit)",
			},
			"indexerTimeoutSec": map[string]interface{}{
				"type":        "number",
				"label":       "Search Timeout (seconds)",
				"description": "Maximum time to wait for indexer/scraper searches (default: 5). Increase if using Aiostreams, which may need more time to respond.",
				"min":         0.1,
				"max":         120,
				"step":        0.1,
			},
			"healthCheckTimeoutSec": map[string]interface{}{
				"type":        "number",
				"label":       "Health Check Timeout (seconds)",
				"description": "Maximum time to wait for manual debrid/direct-stream probes and Usenet health checks (default: 15). Increase this for AIOStreams or external Usenet engines that keep analyzing after the initial check.",
				"min":         1,
				"max":         300,
				"step":        1,
			},
			"maxAlternateTitleSearches": map[string]interface{}{
				"type":        "number",
				"label":       "Max Alternate Title Searches",
				"min":         1,
				"max":         3,
				"step":        1,
				"description": "Maximum additional title names to search per item (1-3; values above 3, or 0, are capped at 3). Each title is searched on every indexer. English and the profile's metadata-language title are always included when available, even if that requires extra slots. Other aliases use the remaining slots.",
			},
			"nzbDownloadBudget": map[string]interface{}{
				"type":        "boolean",
				"label":       "NZB Download Budget",
				"description": "Limit NZB downloads (playback, health checks, track probes) per movie or episode across all indexers and profiles: one grab per release and three in total every 10 minutes, at least 30 seconds apart. Protects indexer grab quotas; fast fallback across many releases is slower. Indexer rate-limit pauses are also saved across restarts while this is on.",
			},
			"maxDailyUsenetQueries": map[string]interface{}{
				"type":        "number",
				"label":       "Max Daily-show Usenet Queries",
				"description": "Maximum tiered query attempts per Usenet indexer for a daily episode (default: 5). Successful formats are tried first on later episodes.",
				"min":         1,
				"max":         10,
				"step":        1,
			},
			"resolutionSettleWindowMs": map[string]interface{}{
				"type":        "number",
				"label":       "Better-ranked Candidate Grace (ms)",
				"description": "After a candidate validates, wait up to this long only when a better-ranked candidate is already resolving. The default is 250 ms. Set 0 for no grace, so the first valid candidate wins immediately. Turn End the Race Early off to wait for all concurrent candidates.",
				"min":         0,
				"step":        50,
				"order":       3,
				"showWhen": map[string]interface{}{
					"operator": "and",
					"conditions": []map[string]interface{}{
						{"field": "resolveFirstReadySource", "value": true},
						{"field": "resolutionEndRaceEarly", "value": true},
					},
				},
				"group":            "earlyResolution",
				"groupLabel":       "Early Resolution Race",
				"groupDescription": "Controls how the concurrent candidate race chooses its winner.",
			},
			"resolutionEndRaceEarly": map[string]interface{}{
				"type":             "boolean",
				"label":            "End the Race Early",
				"description":      "On (default) stops the concurrent race when a winner is chosen; the grace setting below briefly waits for an already-running, better-ranked candidate. Off waits for every concurrent candidate, then selects the best-ranked valid result. This has no effect while Resolve candidates early is off.",
				"order":            2,
				"showWhen":         map[string]interface{}{"field": "resolveFirstReadySource", "value": true},
				"group":            "earlyResolution",
				"groupLabel":       "Early Resolution Race",
				"groupDescription": "Controls how the concurrent candidate race chooses its winner.",
			},
		},
	},
	"debridProviders": map[string]interface{}{
		"label":    "Debrid Services",
		"icon":     "cloud",
		"group":    "providers",
		"order":    1,
		"is_array": true,
		"parent":   "streaming",
		"key":      "debridProviders",
		"fields": map[string]interface{}{
			"name":     map[string]interface{}{"type": "text", "label": "Name", "description": "Provider display name", "order": 1},
			"provider": map[string]interface{}{"type": "select", "label": "Provider", "options": []string{"realdebrid", "torbox", "alldebrid", "debridlink", "premiumize", "torrin"}, "description": "Provider type", "order": 2},
			"apiKey":   map[string]interface{}{"type": "password", "label": "API Key", "description": "Provider API key", "order": 3},
			"enabled":  map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Enable this provider", "order": 4},
			"config.autoClearQueue": map[string]interface{}{
				"type":        "boolean",
				"label":       "Auto-Clear Queue (Torbox)",
				"description": "Clear downloading torrents when hitting active download limit",
				"order":       5,
				"showWhen":    "provider=torbox",
			},
			"proxyEnabled": map[string]interface{}{
				"type":        "boolean",
				"label":       "Use Proxy",
				"description": "Send all traffic for this provider (API calls, link unlocks and stream downloads) through the proxy below. Use when the provider blocks this server's IP. Streams are limited to the proxy's bandwidth, and direct-URL features (direct FFmpeg input, track pre-probing) fall back to streaming through the server.",
				"order":       6,
			},
			"proxyUrl": map[string]interface{}{
				"type":        "password",
				"label":       "Proxy URL",
				"description": "http://, https://, socks5:// or socks5h:// URL, e.g. socks5h://user:pass@host:1080. Required while Use Proxy is on; the provider is skipped rather than connecting directly if it is missing or invalid.",
				"order":       7,
				"showWhen":    map[string]interface{}{"field": "proxyEnabled", "value": true},
			},
		},
	},
	"usenet": map[string]interface{}{
		"label":    "Usenet Servers",
		"icon":     "database",
		"group":    "providers",
		"order":    2,
		"is_array": true,
		"fields": map[string]interface{}{
			"name":        map[string]interface{}{"type": "text", "label": "Name", "description": "Provider name"},
			"host":        map[string]interface{}{"type": "text", "label": "Host", "description": "NNTP server hostname"},
			"port":        map[string]interface{}{"type": "number", "label": "Port", "description": "NNTP port (usually 119 or 563)"},
			"ssl":         map[string]interface{}{"type": "boolean", "label": "SSL", "description": "Use SSL/TLS connection"},
			"username":    map[string]interface{}{"type": "text", "label": "Username", "description": "NNTP username"},
			"password":    map[string]interface{}{"type": "password", "label": "Password", "description": "NNTP password"},
			"connections": map[string]interface{}{"type": "number", "label": "Connections", "description": "Max connections"},
			"enabled":     map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Enable this provider"},
			"backup":      map[string]interface{}{"type": "boolean", "label": "Backup", "description": "Only used when the other servers are missing an article or failing"},
		},
	},
	"usenetStealth": map[string]interface{}{
		"label":       "Stealth Proxy",
		"description": "Optional. Route selected usenet indexers' traffic through an outbound proxy so searches and NZB downloads present the proxy's client profile (TLS/HTTP/headers) instead of mediastorm's — for indexers that only accept *arr-style clients. The proxy is a separate process; enable it per indexer under Indexers > Route via stealth proxy.",
		"icon":        "shield",
		"group":       "providers",
		"order":       3,
		"fields": map[string]interface{}{
			"proxyUrl":          map[string]interface{}{"type": "text", "label": "Proxy URL", "description": "Optional override. Leave empty to use the built-in managed proxy on loopback (mediastorm starts it automatically when an indexer opts in). Set a remote URL to route through your own external proxy instead (requests carry the indexer API key, so keep a remote proxy on a private network or use https). Turn routing on/off per indexer under Indexers > Route via stealth proxy.", "placeholder": "http://127.0.0.1:8191", "order": 0},
			"prowlarrUserAgent": map[string]interface{}{"type": "text", "label": "Prowlarr User-Agent", "description": "Optional. User-Agent the built-in managed proxy sends on searches (its Prowlarr identity). Leave empty for the sensible default shown here. To track a newer Prowlarr release, change only the version number and keep the \"(alpine 3.24.x)\" part: the proxy's TLS handshake is that of the Alpine (OpenSSL 3.5) images, so another OS there, such as a native Ubuntu install's, no longer matches it. Ignored when a remote Proxy URL is set. Applies when the proxy next restarts (automatic).", "placeholder": "Prowlarr/3.1.0.5799 (alpine 3.24.4)", "order": 1},
			"radarrUserAgent":   map[string]interface{}{"type": "text", "label": "Radarr User-Agent", "description": "Optional. User-Agent the built-in managed proxy sends on NZB downloads (its Radarr identity). Same rules as the Prowlarr User-Agent.", "placeholder": "Radarr/7.0.3.10918 (alpine 3.24.4)", "order": 2},
		},
	},
	"usenetPool": map[string]interface{}{
		"label":       "Usenet Server Load",
		"description": "How playback and imports share connections between your Usenet servers.",
		"icon":        "database",
		"group":       "providers",
		"order":       2,
		"fields": map[string]interface{}{
			"loadMode": map[string]interface{}{
				"type":        "select",
				"label":       "Server Load",
				"options":     []map[string]string{{"value": "fill", "label": "Fill first"}, {"value": "balanced", "label": "Balanced"}},
				"description": "Fill first uses servers in list order (use the arrows to reorder; backup servers are only asked after the others miss an article or fail): the next server only gets requests when the ones above it are out of connections. Balanced sends each request to the server expected to deliver it soonest, from its free connections and how fast it has been, so slow servers only get requests once the fast ones are busy.",
				"globalOnly":  true,
				"order":       0,
			},
		},
	},
	"usenetEngines": map[string]interface{}{
		"label":       "Usenet Apps",
		"description": "Connect an optional NZB/WebDAV app such as AltMount, NZBDav, or Decypharr for Usenet playback.",
		"icon":        "download",
		"group":       "providers",
		"order":       3,
		"is_array":    true,
		"fields": map[string]interface{}{
			"name":    map[string]interface{}{"type": "text", "label": "Name", "description": "Display name", "order": 0},
			"type":    map[string]interface{}{"type": "select", "label": "Engine", "options": []map[string]string{{"value": "altmount", "label": "AltMount"}, {"value": "nzbdav", "label": "NZBDav (InfiniDysk)"}, {"value": "nzbdavex", "label": "NZBDavEx"}, {"value": "decypharr", "label": "Decypharr"}}, "description": "External engine type", "required": true, "order": 1},
			"baseUrl": map[string]interface{}{"type": "text", "label": "API URL", "description": "URL used to reach the engine API. You can paste the root URL or the full SAB-compatible API URL.", "placeholder": "http://engine:8080/sabnzbd/api", "required": true, "order": 2},
			"apiPath": map[string]interface{}{
				"type":        "text",
				"label":       "API Path",
				"description": "SAB-compatible API endpoint path. AltMount and Decypharr use /sabnzbd/api; NZBDav and NZBDavEx use /api.",
				"placeholder": "/sabnzbd/api",
				"order":       3,
			},
			"apiKey":              map[string]interface{}{"type": "password", "label": "API Key", "description": "Optional SAB-compatible API key", "order": 4},
			"webdavBaseUrl":       map[string]interface{}{"type": "text", "label": "WebDAV Root Location", "description": "Root WebDAV URL where release-named folders are visible. The test shows sample contents from this location.", "placeholder": "http://engine:8080/webdav/nzbs", "required": true, "order": 5},
			"webdavUsername":      map[string]interface{}{"type": "text", "label": "WebDAV Username", "description": "Optional WebDAV basic-auth username", "order": 6},
			"webdavPassword":      map[string]interface{}{"type": "password", "label": "WebDAV Password", "description": "Optional WebDAV basic-auth password", "order": 7},
			"category":            map[string]interface{}{"type": "text", "label": "Category", "description": "Optional SAB category to assign queued NZBs.", "order": 8},
			"username":            map[string]interface{}{"type": "text", "label": "API Username", "description": "Optional API auth username. For Decypharr login/auth, use the Decypharr username or Arr host.", "order": 9},
			"password":            map[string]interface{}{"type": "password", "label": "API Password", "description": "Optional API auth password/token. For Decypharr login/auth, use the Decypharr password or Arr token.", "order": 10},
			"priority":            map[string]interface{}{"type": "text", "label": "Priority", "description": "Optional SAB-compatible priority", "order": 11},
			"pollIntervalSeconds": map[string]interface{}{"type": "number", "label": "Poll Interval (seconds)", "description": "How often to poll for completion. 0 uses the backend default.", "min": 0, "order": 13},
			"timeoutSeconds":      map[string]interface{}{"type": "number", "label": "Timeout (seconds)", "description": "Maximum wait for engine completion. 0 uses the backend default.", "min": 0, "order": 14},
			"enabled":             map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Enable this engine", "order": 15},
			"allowedProfiles": map[string]interface{}{
				"type":        "multiselect",
				"label":       "Allowed Profiles",
				"description": "Profiles allowed to use this engine. Leave empty for all profiles.",
				"optionsFrom": "profiles",
				"order":       16,
			},
		},
	},
	"filtering": map[string]interface{}{
		"label":       "Result Quality",
		"icon":        "filter",
		"group":       "searchFiltering",
		"order":       1,
		"description": "<strong>Regex format:</strong> Plain text performs a case-insensitive substring match. To use a regex, wrap the complete pattern in forward slashes, for example <code>/\\bREMUX\\b/</code>. Do not add JavaScript flags such as <code>/pattern/i</code>; matching is already case-insensitive. Preferred-term weights are set with the weight control.",
		"fields": map[string]interface{}{
			"maxSizeMovieGb":   map[string]interface{}{"type": "number", "label": "Max Movie Size (GB)", "description": "Maximum movie file size (0 = no limit)"},
			"maxSizeEpisodeGb": map[string]interface{}{"type": "number", "label": "Max Episode Size (GB)", "description": "Maximum episode file size (0 = no limit)"},
			"maxResolution":    map[string]interface{}{"type": "select", "label": "Max Resolution", "options": []string{"", "480p", "720p", "1080p", "2160p"}, "description": "Maximum resolution (empty = no limit)"},
			"splitByService":   map[string]interface{}{"type": "boolean", "label": "Split Debrid/Usenet Settings", "description": "Use separate ranking/filtering values for Debrid and Usenet results. When disabled, the shared settings above apply to all results.", "order": 99},
			"hdrDvPolicy": map[string]interface{}{
				"type":  "select",
				"label": "HDR/DV Policy",
				"options": []map[string]string{
					{"value": "hdr_dv", "label": "All content"},
					{"value": "hdr", "label": "SDR + HDR only"},
					{"value": "none", "label": "SDR only"},
				},
				"description": "Content filtering: 'All content' allows everything. 'SDR + HDR only' excludes DV profile 5 (detected at probe time). 'SDR only' excludes all HDR/DV content.",
			},
			"adaptivePlaybackEnabled": map[string]interface{}{
				"type":        "boolean",
				"label":       "Adaptive Playback",
				"description": "Auto-cap each client's max stream size (from its measured connection speed) and HDR/DV policy (from its display capability). Clients report their own measurements; caps apply at search time. Overrides the size/HDR limits above for that client.",
				"order":       10,
			},
			"adaptiveTargetBufferFactor": map[string]interface{}{
				"type":        "number",
				"label":       "Adaptive Buffer Factor",
				"description": "Fraction of measured throughput a stream's average bitrate may use and still be considered comfortably streamable (0-1, default 0.7). Lower = stricter size caps.",
				"min":         0.1,
				"max":         1.0,
				"step":        0.05,
				"order":       11,
			},
			"realDebridRestrictedTermsFilterEnabled": map[string]interface{}{
				"type":        "boolean",
				"label":       "Skip Real-Debrid Restricted Releases",
				"description": "Skip Real-Debrid resolution for filenames containing WEB-DL, WEB.x264 or WEB.H264 exactly as written (case-sensitive), or WEBRip, BDRip, HDRip, DVDRip, HDTV.x264, HDTV.XviD, BluRay.x264 or a resolution followed by BluRay.DTS (any case). Matching results remain available to all other providers.",
				"order":       12,
			},
			"requiredTerms":          map[string]interface{}{"type": "tags", "label": "Required Terms", "description": "At least one of these terms must match for a result to be kept."},
			"filterOutTerms":         map[string]interface{}{"type": "tags", "label": "Filter Out Terms", "description": "Terms that exclude matching results."},
			"preferredTerms":         map[string]interface{}{"type": "weighted-tags", "label": "Preferred Terms", "description": "Terms to prioritize in results. Higher weights have a stronger influence on ranking."},
			"nonPreferredTerms":      map[string]interface{}{"type": "weighted-tags", "label": "Non-Preferred Terms", "description": "Terms to derank in results. Higher weights apply a stronger penalty. The restricted-file quick add can help when Real Debrid is the sole provider.", "quickAddTerm": resultfilter.RealDebridRestrictedReleaseTerm},
			"downloadPreferredTerms": map[string]interface{}{"type": "weighted-tags", "label": "Download Preferred Terms", "description": "Terms to prioritize only during downloads. They do not affect interactive search or playback prequeue ranking."},
			"unknownTrackPolicy": map[string]interface{}{
				"type":  "select",
				"label": "Unknown Track Preference",
				"options": []map[string]string{
					{"value": "none", "label": "Off"},
					{"value": "audio", "label": "Prefer known audio"},
					{"value": "subtitles", "label": "Prefer known subtitles"},
					{"value": "both", "label": "Prefer known audio and subtitles"},
				},
				"description": "During automatic playback selection, probe resolved candidates and try known audio/subtitle language metadata before falling back to unknown candidates. Does not change manual search ordering.",
				"order":       9,
			},
			"preferredScraper": map[string]interface{}{
				"type":        "select",
				"label":       "Preferred Scraper",
				"description": "Boost results from this scraper when the Preferred Scraper ranking criterion is enabled",
				"order":       10,
				"optionsFrom": "torrentScrapers",
			},
			"servicePriority": map[string]interface{}{
				"type":        "select",
				"label":       "Service Priority",
				"description": "Prioritize results from a specific service type when the Service Priority ranking criterion is enabled",
				"options":     []string{"none", "usenet", "debrid"},
				"order":       11,
			},
		},
	},
	"filtering.debrid": map[string]interface{}{
		"label":  "Debrid Filtering",
		"icon":   "filter",
		"parent": "filtering",
		"key":    "debrid",
		"showWhen": map[string]interface{}{
			"field": "filtering.splitByService",
			"value": true,
		},
		"fields": map[string]interface{}{
			"maxSizeMovieGb":         map[string]interface{}{"type": "number", "label": "Max Movie Size (GB)", "description": "Debrid-only maximum movie file size (0 = no limit)"},
			"maxSizeEpisodeGb":       map[string]interface{}{"type": "number", "label": "Max Episode Size (GB)", "description": "Debrid-only maximum episode file size (0 = no limit)"},
			"maxResolution":          map[string]interface{}{"type": "select", "label": "Max Resolution", "options": []string{"", "480p", "720p", "1080p", "2160p"}, "description": "Debrid-only maximum resolution (empty = inherit/no limit)"},
			"hdrDvPolicy":            map[string]interface{}{"type": "select", "label": "HDR/DV Policy", "options": []map[string]string{{"value": "hdr_dv", "label": "All content"}, {"value": "hdr", "label": "SDR + HDR only"}, {"value": "none", "label": "SDR only"}}},
			"requiredTerms":          map[string]interface{}{"type": "tags", "label": "Required Terms"},
			"filterOutTerms":         map[string]interface{}{"type": "tags", "label": "Filter Out Terms"},
			"preferredTerms":         map[string]interface{}{"type": "weighted-tags", "label": "Preferred Terms"},
			"nonPreferredTerms":      map[string]interface{}{"type": "weighted-tags", "label": "Non-Preferred Terms"},
			"downloadPreferredTerms": map[string]interface{}{"type": "weighted-tags", "label": "Download Preferred Terms"},
			"unknownTrackPolicy":     map[string]interface{}{"type": "select", "label": "Unknown Track Preference", "options": []map[string]string{{"value": "none", "label": "Off"}, {"value": "audio", "label": "Prefer known audio"}, {"value": "subtitles", "label": "Prefer known subtitles"}, {"value": "both", "label": "Prefer known audio and subtitles"}}},
		},
	},
	"filtering.usenet": map[string]interface{}{
		"label":  "Usenet Filtering",
		"icon":   "filter",
		"parent": "filtering",
		"key":    "usenet",
		"showWhen": map[string]interface{}{
			"field": "filtering.splitByService",
			"value": true,
		},
		"fields": map[string]interface{}{
			"maxSizeMovieGb":         map[string]interface{}{"type": "number", "label": "Max Movie Size (GB)", "description": "Usenet-only maximum movie file size (0 = no limit)"},
			"maxSizeEpisodeGb":       map[string]interface{}{"type": "number", "label": "Max Episode Size (GB)", "description": "Usenet-only maximum episode file size (0 = no limit)"},
			"maxResolution":          map[string]interface{}{"type": "select", "label": "Max Resolution", "options": []string{"", "480p", "720p", "1080p", "2160p"}, "description": "Usenet-only maximum resolution (empty = inherit/no limit)"},
			"hdrDvPolicy":            map[string]interface{}{"type": "select", "label": "HDR/DV Policy", "options": []map[string]string{{"value": "hdr_dv", "label": "All content"}, {"value": "hdr", "label": "SDR + HDR only"}, {"value": "none", "label": "SDR only"}}},
			"requiredTerms":          map[string]interface{}{"type": "tags", "label": "Required Terms"},
			"filterOutTerms":         map[string]interface{}{"type": "tags", "label": "Filter Out Terms"},
			"preferredTerms":         map[string]interface{}{"type": "weighted-tags", "label": "Preferred Terms"},
			"nonPreferredTerms":      map[string]interface{}{"type": "weighted-tags", "label": "Non-Preferred Terms"},
			"downloadPreferredTerms": map[string]interface{}{"type": "weighted-tags", "label": "Download Preferred Terms"},
			"unknownTrackPolicy":     map[string]interface{}{"type": "select", "label": "Unknown Track Preference", "options": []map[string]string{{"value": "none", "label": "Off"}, {"value": "audio", "label": "Prefer known audio"}, {"value": "subtitles", "label": "Prefer known subtitles"}, {"value": "both", "label": "Prefer known audio and subtitles"}}},
		},
	},
	"animeFiltering": map[string]interface{}{
		"label": "Anime Preferences",
		"icon":  "globe",
		"group": "searchFiltering",
		"order": 2,
		"fields": map[string]interface{}{
			"animeLanguageEnabled": map[string]interface{}{"type": "boolean", "label": "Anime Language Preference", "description": "When enabled, automatically boost releases matching your preferred language, derank other languages, and filter out raw (unsubtitled) releases for anime content"},
			"animePreferredLanguage": map[string]interface{}{
				"type":  "select",
				"label": "Preferred Anime Language",
				"options": []map[string]string{
					{"value": "eng", "label": "English"},
					{"value": "spa", "label": "Spanish"},
					{"value": "fra", "label": "French"},
					{"value": "deu", "label": "German"},
					{"value": "ita", "label": "Italian"},
					{"value": "por", "label": "Portuguese"},
					{"value": "jpn", "label": "Japanese"},
				},
				"description": "Language to prioritize for anime releases (boosts 'dual audio', preferred language terms; deranks other language terms)",
				"showWhen":    map[string]interface{}{"field": "animeLanguageEnabled", "value": true},
			},
		},
	},
	"ranking": map[string]interface{}{
		"label": "Result Order",
		"icon":  "list",
		"group": "searchFiltering",
		"order": 3,
		"fields": map[string]interface{}{
			"newestReleaseFirst": map[string]interface{}{
				"type":        "boolean",
				"label":       "Newest Release First",
				"description": "Sort all search results by source-reported release time, newest first. Supported by Usenet/Newznab, Jackett/Prowlarr, Nyaa, Internet Archive, and Zilean (using its ingestion time). Torrentio, Comet, MediaFusion, AIOStreams, and StremThru do not expose release timestamps; their results are placed after dated results. An explicit profile or device audio language remains first priority. Other ranking criteria are ignored when this is enabled.",
				"order":       0,
			},
			"preferSameRelease": map[string]interface{}{
				"type":        "boolean",
				"label":       "Prefer Same Release as Last Episode",
				"description": "For TV episodes, move results from the release group you last played for that show to the top (same group, source and resolution first), so a season keeps coming from one release line. Both automatic picks and sources you pick by hand count. Quality presets do not override this: the preset filters and ranks first, then matching results move up. Falls back to the normal order when no result matches. Pre-queue uses the full ranked search when this applies.",
				"order":       1,
			},
			"splitByService": map[string]interface{}{"type": "boolean", "label": "Split Debrid/Usenet Ranking", "description": "Rank Debrid and Usenet results independently with their service-specific criteria, then merge the two ordered lists using the shared Overall Ranking criteria."},
		},
	},
	"ranking.criteria": map[string]interface{}{
		"label":    "Ranking Criteria",
		"icon":     "shuffle",
		"is_array": true,
		"parent":   "ranking",
		"key":      "criteria",
		"fields": map[string]interface{}{
			"id":      map[string]interface{}{"type": "text", "label": "ID", "description": "Criterion identifier", "readonly": true, "order": 0},
			"name":    map[string]interface{}{"type": "text", "label": "Name", "description": "Criterion name", "readonly": true, "order": 1},
			"enabled": map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Use this criterion for ranking", "order": 2},
			"order":   map[string]interface{}{"type": "number", "label": "Order", "description": "Sort priority (lower = higher priority)", "order": 3},
		},
	},
	"ranking.debrid.criteria": map[string]interface{}{
		"label":    "Debrid Ranking Criteria",
		"icon":     "shuffle",
		"is_array": true,
		"parent":   "ranking",
		"key":      "debrid",
		"showWhen": map[string]interface{}{
			"field": "ranking.splitByService",
			"value": true,
		},
		"fields": map[string]interface{}{},
	},
	"ranking.usenet.criteria": map[string]interface{}{
		"label":    "Usenet Ranking Criteria",
		"icon":     "shuffle",
		"is_array": true,
		"parent":   "ranking",
		"key":      "usenet",
		"showWhen": map[string]interface{}{
			"field": "ranking.splitByService",
			"value": true,
		},
		"fields": map[string]interface{}{},
	},
	// Server-wide Live TV playback. Providers are configured in live.sources; the rest of this
	// section's fields are the old single-source settings, hidden (see hideLegacyLiveFields).
	"live": map[string]interface{}{
		"label":    "Live TV Playback",
		"icon":     "tv",
		"group":    "providers",
		"order":    2,
		"testable": true,
		"fields": map[string]interface{}{
			"requireAccountAssignment": map[string]interface{}{"type": "boolean", "label": "Require Account Assignment", "description": "Deny unassigned providers and prevent profile settings from defining additional providers. Assign accounts before enabling this for an existing server.", "order": 0, "globalOnly": true},
			"allowedAccounts":          map[string]interface{}{"type": "multiselect", "label": "Legacy Provider Accounts", "optionsFrom": "accounts", "description": "Access to the older single-provider connection. Named providers have their own account assignments.", "order": 0.1, "globalOnly": true},

			"mode":                    map[string]interface{}{"type": "select", "label": "Source Type", "options": []map[string]string{{"value": "m3u", "label": "M3U Playlist URL"}, {"value": "hdhomerun", "label": "HDHomeRun"}, {"value": "xtream", "label": "Xtream Codes"}, {"value": "stremio", "label": "Stremio Addon"}, {"value": "stalker", "label": "Stalker Portal"}}, "description": "How to source the IPTV playlist", "order": 0},
			"hdhomerunHost":           map[string]interface{}{"type": "text", "label": "HDHomeRun Tuner Address", "description": "Tuner IP or hostname reachable from the backend (for example 192.168.1.100 or hdhomerun.local). Channels are loaded automatically from the tuner.", "placeholder": "192.168.1.100", "required": true, "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 5, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideEmail":     map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Email", "description": "Email associated with your HDHomeRun account. Required, together with the guide device IDs, to download the full guide. Without both, only the limited guide from automatic tuner authentication is available.", "placeholder": "you@example.com", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 6, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideDeviceIds": map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Device IDs", "description": "Comma-separated 8-character device IDs shown in the tuner web UI, for example 10AFFFFF,10BFFFFF. Required, together with the guide email, to download the full guide. The tuner address is still required for channels and playback.", "placeholder": "10AFFFFF,10BFFFFF", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 7, "group": "connection", "groupLabel": "Connection"},
			"playlistUrl":             map[string]interface{}{"type": "text", "label": "Playlist URL", "description": "M3U playlist URL", "showWhen": map[string]interface{}{"field": "mode", "value": "m3u"}, "order": 1},
			"manifestUrl":             map[string]interface{}{"type": "text", "label": "Manifest URL", "description": "Stremio addon manifest URL (e.g. https://example.com/manifest.json). Channels are built from the addon's catalogs.", "placeholder": "https://example.com/manifest.json", "showWhen": map[string]interface{}{"field": "mode", "value": "stremio"}, "order": 1},
			"proxyUrl":                map[string]interface{}{"type": "text", "label": "Proxy URL", "description": "Optional proxy for Live TV provider requests (for example socks5://127.0.0.1:18080).", "placeholder": "socks5://127.0.0.1:18080", "order": 2},
			"xtreamHost":              map[string]interface{}{"type": "text", "label": "Server URL", "description": "Xtream Codes server URL (e.g., http://example.com:8080)", "placeholder": "http://example.com:8080", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 2},
			"xtreamUsername":          map[string]interface{}{"type": "text", "label": "Username", "description": "Xtream Codes username", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 3},
			"xtreamPassword":          map[string]interface{}{"type": "password", "label": "Password", "description": "Xtream Codes password", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 4},
			"stalkerPortalUrl":        map[string]interface{}{"type": "text", "label": "Portal URL", "description": "Stalker/Ministra portal URL.", "placeholder": "http://provider.example/stalker_portal/c/", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 2},
			"stalkerMac":              map[string]interface{}{"type": "password", "label": "MAC Address", "description": "Authorized MAG device MAC address.", "placeholder": "00:1A:79:00:00:00", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 3},
			"stalkerModel":            map[string]interface{}{"type": "text", "label": "MAG Model", "description": "Device model sent to the portal (default MAG254).", "placeholder": "MAG254", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 4},
			"stalkerSerialNumber":     map[string]interface{}{"type": "password", "label": "Serial Number", "description": "Optional provider-issued MAG serial number.", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 5},
			"stalkerDeviceId":         map[string]interface{}{"type": "password", "label": "Device ID", "description": "Optional portal device ID.", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 6},
			"stalkerDeviceId2":        map[string]interface{}{"type": "password", "label": "Device ID 2", "description": "Optional secondary portal device ID.", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 7},
			"stalkerSignature":        map[string]interface{}{"type": "password", "label": "Signature", "description": "Optional portal device signature.", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 8},
			"maxStreams":              map[string]interface{}{"type": "number", "label": "Max Streams", "description": "Maximum concurrent Live TV streams per provider (0 = unlimited)", "order": 5},
			"streamFormat":            map[string]interface{}{"type": "select", "label": "Stream Format", "description": "HLS re-segments the stream via FFmpeg (more compatible). Direct proxies the source stream (lower latency, less CPU).", "options": []map[string]string{{"value": "hls", "label": "HLS"}, {"value": "direct", "label": "Direct (MPEG-TS)"}}, "order": 6},
			"playlistCacheTtlHours":   map[string]interface{}{"type": "number", "label": "Cache TTL (hours)", "description": "Playlist cache duration", "order": 7},
			"probeSizeMb":             map[string]interface{}{"type": "number", "label": "Probe Size (MB)", "description": "FFmpeg probesize for stream analysis (0 = default ~5MB). Higher values improve stability but increase initial buffering.", "order": 8},
			"analyzeDurationSec":      map[string]interface{}{"type": "number", "label": "Analyze Duration (sec)", "description": "FFmpeg analyzeduration in seconds (0 = default ~5s). Higher values help with problematic streams.", "order": 9},
			"lowLatency":              map[string]interface{}{"type": "boolean", "label": "Low Latency Mode", "description": "Reduce buffering for lower latency (may cause instability with poor connections)", "order": 10},
			"timeshiftMinutes":        map[string]interface{}{"type": "number", "label": "Timeshift Window (minutes)", "description": "How far back a live channel can be paused or rewound in the native Android TV app (not the older Expo-based one) and in Jellyfin apps through the Jellyfin bridge (except with both video and audio transcoding disabled there). The server keeps the window as HLS segments on its disk while the channel plays, and channels tune through HLS instead of direct. 0 (the default) turns it off; at most 240. Other apps ignore it: the native Apple TV app keeps its own window on the device, and the Expo apps stay live-only.", "placeholder": "0", "min": 0, "max": 240, "step": 1, "order": 10.5},
			"comskip.enabled":         map[string]interface{}{"type": "boolean", "label": "Detect Commercials in Recordings", "description": "Run comskip on finished recordings to find their commercial breaks, kept as an .edl file next to each recording. Jellyfin apps through the Jellyfin bridge get them as commercial segments, which jellyfin-web skips or offers to skip per its playback settings. Existing recordings are analysed too, one at a time at low priority (about two CPU cores for a few minutes per hour of recording). Turning it off stops the analysis and the segments; the .edl files stay. Detection is not exact: breaks may start or end some seconds off.", "order": 10.6, "group": "comskip", "groupLabel": "Commercial Detection"},
			"comskip.path":            map[string]interface{}{"type": "text", "label": "comskip Binary", "description": "Path to the comskip binary. Leave empty for the one in the Docker image (comskip on PATH).", "placeholder": "comskip", "showWhen": map[string]interface{}{"field": "comskip.enabled", "value": true}, "order": 10.7, "group": "comskip", "groupLabel": "Commercial Detection"},
			"comskip.iniPath":         map[string]interface{}{"type": "text", "label": "comskip.ini", "description": "Optional comskip.ini to tune detection. It must keep output_edl=1. Leave empty for comskip's detection defaults with EDL output only.", "placeholder": "/root/cache/comskip.ini", "showWhen": map[string]interface{}{"field": "comskip.enabled", "value": true}, "order": 10.8, "group": "comskip", "groupLabel": "Commercial Detection"},
			"filtering.maxChannels":   map[string]interface{}{"type": "number", "label": "Max Total Channels", "description": "Overall channel limit (0 = no limit)", "order": 12},
			// EPG (Electronic Program Guide) settings
			"epg.enabled":              map[string]interface{}{"type": "boolean", "label": "Enable EPG", "description": "Enable Electronic Program Guide for live TV channels", "order": 13},
			"epg.xmltvUrl":             map[string]interface{}{"type": "text", "label": "XMLTV URL", "description": "URL to XMLTV EPG data (supports .xml and .xml.gz). For Xtream or HDHomeRun, leave empty to fetch the guide automatically. HDHomeRun provides 2 days free or 14 days with a DVR guide subscription, refreshed every 20-28 hours.", "placeholder": "http://example.com/epg.xml.gz", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 14},
			"epg.refreshIntervalHours": map[string]interface{}{"type": "number", "label": "EPG Refresh Interval (hours)", "description": "How often to refresh EPG data (default: 12)", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 15},
			"epg.retentionDays":        map[string]interface{}{"type": "number", "label": "EPG Retention (days)", "description": "How many days of EPG data to keep (default: 7)", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 16},
			"epg.timeOffsetMinutes":    map[string]interface{}{"type": "number", "label": "EPG Time Offset (minutes)", "description": "Shift EPG program times by this many minutes. Use positive values to move programs forward, negative to move them backward.", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 17},
		},
	},
	"live.sources": map[string]interface{}{
		"label":    "Live TV",
		"icon":     "tv",
		"group":    "providers",
		"order":    2,
		"is_array": true,
		"parent":   "live",
		"key":      "sources",
		"fields": map[string]interface{}{
			"id":      map[string]interface{}{"type": "text", "label": "ID", "description": "Stable source identifier. Leave blank to auto-generate.", "order": 0, "group": "source", "groupLabel": "Source", "groupDescription": "Identity and how this provider is sourced."},
			"name":    map[string]interface{}{"type": "text", "label": "Name", "description": "Display name shown in the apps.", "order": 1, "group": "source", "groupLabel": "Source", "groupDescription": "Identity and how this provider is sourced."},
			"mode":    map[string]interface{}{"type": "select", "label": "Source Type", "options": []map[string]string{{"value": "m3u", "label": "M3U Playlist URL"}, {"value": "hdhomerun", "label": "HDHomeRun"}, {"value": "xtream", "label": "Xtream Codes"}, {"value": "stremio", "label": "Stremio Addon"}, {"value": "stalker", "label": "Stalker Portal"}}, "description": "How to source this IPTV provider.", "order": 2, "group": "source", "groupLabel": "Source", "groupDescription": "Identity and how this provider is sourced."},
			"enabled": map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Include this source in Live TV.", "order": 3, "group": "source", "groupLabel": "Source", "groupDescription": "Identity and how this provider is sourced."},
			"allowedAccounts": map[string]interface{}{
				"type": "multiselect", "label": "Allowed Accounts", "optionsFrom": "accounts", "order": 3.5, "globalOnly": true,
				"description": "Select the households that may use this provider. An explicit empty selection grants access to nobody. Existing profile restrictions apply in addition.",
				"group":       "source", "groupLabel": "Source",
			},
			"allowedProfiles": map[string]interface{}{
				"type":             "multiselect",
				"label":            "Allowed Profiles",
				"description":      "Profiles allowed to use this Live TV source. Leave empty for all profiles.",
				"optionsFrom":      "profiles",
				"order":            4,
				"group":            "source",
				"groupLabel":       "Source",
				"groupDescription": "Identity and how this provider is sourced.",
			},
			"hdhomerunHost":            map[string]interface{}{"type": "text", "label": "HDHomeRun Tuner Address", "description": "Tuner IP or hostname reachable from the backend (for example 192.168.1.100 or hdhomerun.local). Channels are loaded automatically from the tuner.", "placeholder": "192.168.1.100", "required": true, "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 5, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideEmail":      map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Email", "description": "Email associated with your HDHomeRun account. Required, together with the guide device IDs, to download the full guide. Without both, only the limited guide from automatic tuner authentication is available.", "placeholder": "you@example.com", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 6, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideDeviceIds":  map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Device IDs", "description": "Comma-separated 8-character device IDs shown in the tuner web UI, for example 10AFFFFF,10BFFFFF. Required, together with the guide email, to download the full guide. The tuner address is still required for channels and playback.", "placeholder": "10AFFFFF,10BFFFFF", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 7, "group": "connection", "groupLabel": "Connection"},
			"playlistUrl":              map[string]interface{}{"type": "text", "label": "Playlist URL", "description": "M3U playlist URL.", "showWhen": map[string]interface{}{"field": "mode", "value": "m3u"}, "order": 5, "group": "connection", "groupLabel": "Connection", "groupDescription": "Server, proxy, and credentials for reaching this provider."},
			"manifestUrl":              map[string]interface{}{"type": "text", "label": "Manifest URL", "description": "Stremio addon manifest URL (e.g. https://example.com/manifest.json). Channels are built from the addon's catalogs.", "placeholder": "https://example.com/manifest.json", "showWhen": map[string]interface{}{"field": "mode", "value": "stremio"}, "order": 6, "group": "connection", "groupLabel": "Connection", "groupDescription": "Server, proxy, and credentials for reaching this provider."},
			"proxyUrl":                 map[string]interface{}{"type": "text", "label": "Proxy URL", "description": "Optional proxy for this Live TV source (for example socks5://127.0.0.1:18080).", "placeholder": "socks5://127.0.0.1:18080", "order": 7, "group": "connection", "groupLabel": "Connection", "groupDescription": "Server, proxy, and credentials for reaching this provider."},
			"xtreamHost":               map[string]interface{}{"type": "text", "label": "Server URL", "description": "Xtream Codes server URL (e.g., http://example.com:8080)", "placeholder": "http://example.com:8080", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 8, "group": "connection", "groupLabel": "Connection", "groupDescription": "Server, proxy, and credentials for reaching this provider."},
			"xtreamUsername":           map[string]interface{}{"type": "text", "label": "Username", "description": "Xtream Codes username", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 9, "group": "connection", "groupLabel": "Connection", "groupDescription": "Server, proxy, and credentials for reaching this provider."},
			"xtreamPassword":           map[string]interface{}{"type": "password", "label": "Password", "description": "Xtream Codes password", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 10, "group": "connection", "groupLabel": "Connection", "groupDescription": "Server, proxy, and credentials for reaching this provider."},
			"stalkerPortalUrl":         map[string]interface{}{"type": "text", "label": "Portal URL", "description": "Stalker/Ministra portal URL.", "placeholder": "http://provider.example/stalker_portal/c/", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 8, "group": "connection"},
			"stalkerMac":               map[string]interface{}{"type": "password", "label": "MAC Address", "description": "Authorized MAG device MAC address.", "placeholder": "00:1A:79:00:00:00", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 9, "group": "connection"},
			"stalkerModel":             map[string]interface{}{"type": "text", "label": "MAG Model", "placeholder": "MAG254", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 10, "group": "connection"},
			"stalkerSerialNumber":      map[string]interface{}{"type": "password", "label": "Serial Number", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 11, "group": "connection"},
			"stalkerDeviceId":          map[string]interface{}{"type": "password", "label": "Device ID", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 12, "group": "connection"},
			"stalkerDeviceId2":         map[string]interface{}{"type": "password", "label": "Device ID 2", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 13, "group": "connection"},
			"stalkerSignature":         map[string]interface{}{"type": "password", "label": "Signature", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 14, "group": "connection"},
			"maxStreams":               map[string]interface{}{"type": "number", "label": "Max Streams", "description": "Maximum concurrent Live TV streams for this source (0 = unlimited)", "order": 11, "group": "playback", "groupLabel": "Playback", "groupDescription": "Stream limits and FFmpeg tuning for this source."},
			"streamFormat":             map[string]interface{}{"type": "select", "label": "Stream Format", "description": "HLS re-segments the stream via FFmpeg (more compatible). Direct proxies the source stream (lower latency, less CPU).", "options": []map[string]string{{"value": "hls", "label": "HLS"}, {"value": "direct", "label": "Direct (MPEG-TS)"}}, "order": 12, "group": "playback", "groupLabel": "Playback", "groupDescription": "Stream limits and FFmpeg tuning for this source."},
			"playlistCacheTtlHours":    map[string]interface{}{"type": "number", "label": "Cache TTL (hours)", "description": "Playlist cache duration", "order": 13, "group": "playback", "groupLabel": "Playback", "groupDescription": "Stream limits and FFmpeg tuning for this source."},
			"probeSizeMb":              map[string]interface{}{"type": "number", "label": "Probe Size (MB)", "description": "FFmpeg probesize for stream analysis (0 = default ~5MB). Higher values improve stability but increase initial buffering.", "order": 14, "group": "playback", "groupLabel": "Playback", "groupDescription": "Stream limits and FFmpeg tuning for this source."},
			"analyzeDurationSec":       map[string]interface{}{"type": "number", "label": "Analyze Duration (sec)", "description": "FFmpeg analyzeduration in seconds (0 = default ~5s). Higher values help with problematic streams.", "order": 15, "group": "playback", "groupLabel": "Playback", "groupDescription": "Stream limits and FFmpeg tuning for this source."},
			"lowLatency":               map[string]interface{}{"type": "boolean", "label": "Low Latency Mode", "description": "Reduce buffering for lower latency (may cause instability with poor connections)", "order": 16, "group": "playback", "groupLabel": "Playback", "groupDescription": "Stream limits and FFmpeg tuning for this source."},
			"filtering.maxChannels":    map[string]interface{}{"type": "number", "label": "Max Total Channels", "description": "Overall channel limit for this source (0 = no limit)", "order": 18, "group": "channelFiltering", "groupLabel": "Channel Limit", "groupDescription": "Cap how many channels this source provides. Which categories and channels people get is managed under Live TV lineup."},
			"epg.enabled":              map[string]interface{}{"type": "boolean", "label": "Enable EPG", "description": "Enable Electronic Program Guide for this source", "order": 19, "group": "epg", "groupLabel": "Electronic Program Guide", "groupDescription": "Program guide data for this source's channels."},
			"epg.xmltvUrl":             map[string]interface{}{"type": "text", "label": "XMLTV URL", "description": "URL to XMLTV EPG data (supports .xml and .xml.gz). For Xtream or HDHomeRun, leave empty to fetch the guide automatically. HDHomeRun provides 2 days free or 14 days with a DVR guide subscription, refreshed every 20-28 hours.", "placeholder": "http://example.com/epg.xml.gz", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 20, "group": "epg", "groupLabel": "Electronic Program Guide", "groupDescription": "Program guide data for this source's channels."},
			"epg.refreshIntervalHours": map[string]interface{}{"type": "number", "label": "EPG Refresh Interval (hours)", "description": "How often to refresh EPG data (default: 12)", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 21, "group": "epg", "groupLabel": "Electronic Program Guide", "groupDescription": "Program guide data for this source's channels."},
			"epg.retentionDays":        map[string]interface{}{"type": "number", "label": "EPG Retention (days)", "description": "How many days of EPG data to keep (default: 7)", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 22, "group": "epg", "groupLabel": "Electronic Program Guide", "groupDescription": "Program guide data for this source's channels."},
			"epg.timeOffsetMinutes":    map[string]interface{}{"type": "number", "label": "EPG Time Offset (minutes)", "description": "Shift EPG program times by this many minutes. Use positive values to move programs forward, negative to move them backward.", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 23, "group": "epg", "groupLabel": "Electronic Program Guide", "groupDescription": "Program guide data for this source's channels."},
		},
	},
	"indexers": map[string]interface{}{
		"label":    "Usenet Search Sources",
		"icon":     "search",
		"group":    "providers",
		"order":    0,
		"is_array": true,
		"fields": map[string]interface{}{
			"name":       map[string]interface{}{"type": "text", "label": "Name", "description": "Indexer name", "order": 0},
			"url":        map[string]interface{}{"type": "text", "label": "URL", "description": "Indexer API URL. For Prowlarr, use the Prowlarr base URL and the backend will add each enabled usenet indexer on save.", "placeholder": "http://prowlarr:9696", "order": 1},
			"apiKey":     map[string]interface{}{"type": "password", "label": "API Key", "description": "Indexer API key", "order": 2},
			"type":       map[string]interface{}{"type": "select", "label": "Type", "options": []string{"newznab", "prowlarr"}, "description": "Indexer type. Choose Prowlarr to discover enabled usenet indexers from a base Prowlarr URL.", "order": 3},
			"categories": map[string]interface{}{"type": "text", "label": "Categories", "description": "Comma-separated newznab category IDs to filter results (e.g., 2000,2010,2020 for movies, 5000,5010,5020 for TV). Leave empty to search all categories.", "placeholder": "2000,5000", "order": 4},
			"enabled":    map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Enable this indexer", "order": 5},
			"allowedProfiles": map[string]interface{}{
				"type":        "multiselect",
				"label":       "Allowed Profiles",
				"description": "Profiles allowed to search this indexer. Leave empty for all profiles.",
				"optionsFrom": "profiles",
				"order":       6,
			},
			"userAgent":             map[string]interface{}{"type": "text", "label": "User-Agent Override", "description": "Optional User-Agent sent for searches and NZB downloads from this indexer. Use when an indexer rejects requests that don't come from a current *arr tool (e.g. 403 \"tool is not on the newest version\"). Leave empty for the default.", "placeholder": "Sonarr/4.0.20.3014 (ubuntu 24.04)", "order": 7},
			"stealthProxy":          map[string]interface{}{"type": "boolean", "label": "Route via stealth proxy", "description": "Route this indexer's searches and NZB downloads through the Usenet stealth proxy (set its URL under Usenet > Stealth Proxy), so they present the proxy's client profile instead of mediastorm's. Off by default. Uses the built-in proxy unless a Proxy URL is set under Usenet > Stealth Proxy.", "order": 8, "group": "stealth", "groupLabel": "Stealth Proxy", "groupDescription": "Make this indexer's traffic look like a real *arr client. Routing must be on for the options below to take effect."},
			"stealthMovieIdSearch":  map[string]interface{}{"type": "boolean", "label": "Movie ID search", "description": "Only with stealth routing on. Search movies by ID (t=movie&imdbid) like Radarr instead of a free-text title query, so the indexer sees an *arr-style request. A free-text query still runs in parallel as a fallback for indexers without movie-search support.", "order": 9, "group": "stealth"},
			"stealthAutoCategories": map[string]interface{}{"type": "boolean", "label": "Auto categories", "description": "Only with stealth routing on and no Categories set above. Scope searches to the standard Newznab category for the media type (movies 2000 / TV 5000) like Radarr/Sonarr, instead of an uncategorised search.", "order": 10, "group": "stealth"},
			"stealthCapsHandshake":  map[string]interface{}{"type": "boolean", "label": "Caps handshake", "description": "Only with stealth routing on. Occasionally fetch the indexer's capabilities (t=caps) through the proxy, like a real Prowlarr. Throttled to once per indexer every few hours; best-effort and never affects a search.", "order": 11, "group": "stealth"},
		},
	},
	"torrentScrapers": map[string]interface{}{
		"label":       "Torrent & Streaming Sources",
		"description": "Configure search addons used for debrid and direct playback discovery. Some sources return torrent candidates (Torrentio, Jackett, Zilean, Nyaa), while others may return ready-to-play direct stream URLs (AIOStreams, Direct Stremio, Comet, MediaFusion, Internet Archive). Streaming mode still controls whether playback uses Usenet, Debrid, or Hybrid resolution.",
		"icon":        "magnet",
		"group":       "providers",
		"order":       1,
		"is_array":    true,
		"fields": map[string]interface{}{
			"name":                     map[string]interface{}{"type": "text", "label": "Name", "description": "Scraper name", "order": 0},
			"type":                     map[string]interface{}{"type": "select", "label": "Type", "options": []string{"torrentio", "prowlarr", "jackett", "zilean", "aiostreams", "stremio-direct", "nyaa", "comet", "mediafusion", "internetarchive"}, "description": "Source/addon type", "order": 1},
			"options":                  map[string]interface{}{"type": "text", "label": "Options", "description": `Torrentio URL path options, not a full addon URL. Use the <a href="https://torrentio.strem.fun/configure" target="_blank" rel="noopener noreferrer">Torrentio configurator</a>, then copy only the options segment before /stream (for example: sort=qualitysize|qualityfilter=480p,scr,cam).`, "showWhen": map[string]interface{}{"field": "type", "value": "torrentio"}, "order": 2, "placeholder": "sort=qualitysize|qualityfilter=480p,scr,cam"},
			"url":                      map[string]interface{}{"type": "text", "label": "URL", "description": "API URL. For Prowlarr, use the Prowlarr base URL and the backend will add each enabled torrent indexer on save. For AIOStreams, Direct Stremio, Comet, and MediaFusion, use the full Stremio addon manifest URL. Credential-bearing Direct Stremio URLs are write-only. For Torrentio, this can replace https://torrentio.strem.fun. For Internet Archive, leave blank unless testing another archive.org-compatible host.", "showWhen": map[string]interface{}{"operator": "or", "conditions": []map[string]interface{}{{"field": "type", "value": "prowlarr"}, {"field": "type", "value": "jackett"}, {"field": "type", "value": "zilean"}, {"field": "type", "value": "aiostreams"}, {"field": "type", "value": "stremio-direct"}, {"field": "type", "value": "comet"}, {"field": "type", "value": "mediafusion"}, {"field": "type", "value": "internetarchive"}, {"field": "type", "value": "torrentio"}}}, "order": 3, "placeholder": "https://addon.example/config/manifest.json"},
			"apiKey":                   map[string]interface{}{"type": "password", "label": "API Key", "description": "Prowlarr or Jackett API key", "showWhen": map[string]interface{}{"operator": "or", "conditions": []map[string]interface{}{{"field": "type", "value": "prowlarr"}, {"field": "type", "value": "jackett"}}}, "order": 4},
			"config.passthroughFormat": map[string]interface{}{"type": "boolean", "label": "Passthrough Format", "description": "Show AIOStreams' raw provider-formatted name and details in manual selection. This does not change MediaStorm filtering or result ordering.", "showWhen": map[string]interface{}{"field": "type", "value": "aiostreams"}, "order": 5},
			"config.category":          map[string]interface{}{"type": "select", "label": "Category", "options": []string{"1_0", "1_2", "1_3", "1_4"}, "description": "Nyaa category (1_0=All Anime, 1_2=English-translated, 1_3=Non-English, 1_4=Raw)", "showWhen": map[string]interface{}{"field": "type", "value": "nyaa"}, "order": 6},
			"config.filter":            map[string]interface{}{"type": "select", "label": "Filter", "options": []string{"0", "1", "2"}, "description": "Nyaa filter (0=All, 1=No remakes, 2=Trusted only)", "showWhen": map[string]interface{}{"field": "type", "value": "nyaa"}, "order": 7},
			"enabled":                  map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Enable this scraper", "order": 8},
			"skipNameFiltering":        map[string]interface{}{"type": "boolean", "label": "Skip Name Matching", "description": "Trust this source's results instead of matching filenames to the requested title, year, or episode. Useful for addons with numeric filenames. Size, resolution, HDR, and required/excluded term filters still apply.", "order": 10},
			"allowedProfiles": map[string]interface{}{
				"type":        "multiselect",
				"label":       "Allowed Profiles",
				"description": "Profiles allowed to use this source. Leave empty for all profiles.",
				"optionsFrom": "profiles",
				"order":       9,
			},
		},
	},
	// Person-only section rendered by settings.html; values live on the profile
	// record (the apps read them there), saved through the profile endpoints.
	"personSharing": map[string]interface{}{
		"label":       "Sharing & Privacy",
		"icon":        "users",
		"group":       "experience",
		"order":       50,
		"custom":      true,
		"profileOnly": true,
		"fields":      map[string]interface{}{},
	},
	"playback": map[string]interface{}{
		"label": "Playback Experience",
		"icon":  "play",
		"group": "experience",
		"order": 0,
		"fields": map[string]interface{}{
			"maxConcurrentStreams":          map[string]interface{}{"type": "number", "label": "Max Concurrent Streams", "description": "In global settings: total streams across the whole server. For a person: that person's own limit, within their household's limit (set on Households & people). 0 = unlimited.", "min": 0, "order": 0.5, "noDeviceScope": true, "notUserEditable": true, "group": "streamLimits", "groupLabel": "Stream Limits"},
			"preferredPlayer":               map[string]interface{}{"type": "select", "label": "Preferred Player", "options": []string{"native", "infuse", "outplayer", "vlc", "mxplayer", "kodi"}, "description": "Default video player", "order": 1},
			"preferredAudioLanguage":        map[string]interface{}{"type": "text", "label": "Audio Language", "description": "Three-letter ISO 639-2 code (e.g., eng, spa, fra, deu, jpn). Add a region to prefer a regional dub: fr-CA (VFQ), fr-FR (VFF), es-419 (Latino), es-ES, pt-BR, pt-PT", "order": 2},
			"preferredSubtitleLanguage":     map[string]interface{}{"type": "text", "label": "Subtitle Language", "description": "Three-letter ISO 639-2 code (e.g., eng, spa, fra, deu, jpn)", "order": 3, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"allowedTrackLanguages":         map[string]interface{}{"type": "checkboxes", "label": "Languages Shown in Player", "description": "Only show embedded audio/subtitle tracks and online search/translation targets in these languages. Leave empty to show all languages.", "order": 3, "options": []map[string]string{{"value": "eng", "label": "English"}, {"value": "fra", "label": "French"}, {"value": "spa", "label": "Spanish"}, {"value": "deu", "label": "German"}, {"value": "ita", "label": "Italian"}, {"value": "por", "label": "Portuguese"}, {"value": "nld", "label": "Dutch"}, {"value": "pol", "label": "Polish"}, {"value": "rus", "label": "Russian"}, {"value": "jpn", "label": "Japanese"}, {"value": "kor", "label": "Korean"}, {"value": "zho", "label": "Chinese"}, {"value": "ara", "label": "Arabic"}, {"value": "heb", "label": "Hebrew"}, {"value": "swe", "label": "Swedish"}, {"value": "nor", "label": "Norwegian"}, {"value": "dan", "label": "Danish"}, {"value": "fin", "label": "Finnish"}, {"value": "hrv", "label": "Croatian"}, {"value": "srp", "label": "Serbian"}, {"value": "bos", "label": "Bosnian"}}},
			"preferredSubtitleMode":         map[string]interface{}{"type": "select", "label": "Subtitle Mode", "options": []string{"off", "forced-only", "foreign-audio", "on"}, "description": "Default subtitle behavior. foreign-audio: forced subtitles when the audio is in your language, full subtitles when it is not", "order": 4, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleSize":                  map[string]interface{}{"type": "number", "label": "Subtitle Size", "description": "Subtitle size scaling factor (1.0 = default, 0.5 = half, 2.0 = double)", "step": 0.05, "min": 0.25, "max": 3.0, "order": 5, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleUseCropDetectPosition": map[string]interface{}{"type": "boolean", "label": "Crop-Detect Subtitle Position", "description": "Place subtitles using detected video letterbox bars. Disable to use the player default height.", "order": 6, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleColor":                 map[string]interface{}{"type": "color", "label": "Subtitle Color", "description": "Subtitle text color", "order": 7, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleOpacity":               map[string]interface{}{"type": "number", "label": "Subtitle Opacity", "description": "Subtitle text opacity (0 = transparent, 1 = opaque)", "step": 0.05, "min": 0, "max": 1, "order": 8, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleFont":                  map[string]interface{}{"type": "select", "label": "Subtitle Font", "options": []map[string]string{{"value": "", "label": "Player Default"}, {"value": "sans", "label": "Sans Serif"}, {"value": "serif", "label": "Serif"}, {"value": "mono", "label": "Monospace"}, {"value": "rounded", "label": "Rounded"}}, "description": "Portable font family for SRT/VTT subtitles. Native players map these to bundled or system fonts on iOS, tvOS, and Android.", "order": 9, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleBold":                  map[string]interface{}{"type": "boolean", "label": "Bold Subtitles", "description": "Use a bold typeface for SRT/VTT subtitles", "order": 10, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleOutlineEnabled":        map[string]interface{}{"type": "boolean", "label": "Subtitle Outline", "description": "Show a text outline around subtitles", "order": 11, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleOutlineColor":          map[string]interface{}{"type": "color", "label": "Subtitle Outline Color", "description": "Subtitle outline color", "order": 12, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleOutlineWeight":         map[string]interface{}{"type": "number", "label": "Subtitle Outline Weight", "description": "Subtitle outline weight (0 = skinniest, 1 = heaviest)", "step": 0.05, "min": 0, "max": 1, "order": 13, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleBackgroundEnabled":     map[string]interface{}{"type": "boolean", "label": "Subtitle Background", "description": "Show a background box behind subtitles", "order": 14, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleBackgroundColor":       map[string]interface{}{"type": "color", "label": "Subtitle Background Color", "description": "Subtitle background box color", "order": 15, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"subtitleBackgroundOpacity":     map[string]interface{}{"type": "number", "label": "Subtitle Background Opacity", "description": "Subtitle background opacity (0 = transparent, 1 = opaque)", "step": 0.05, "min": 0, "max": 1, "order": 16, "group": "subtitleAppearance", "groupLabel": "Subtitle Appearance", "groupDescription": "Language, mode, typography, outline, and background for text subtitles."},
			"pauseWhenAppInactive":          map[string]interface{}{"type": "boolean", "label": "Pause When App Is Covered", "description": "Pause playback when the app becomes inactive or backgrounded. Disable this to keep playback running when system UI or another full-screen layer covers the screen.", "order": 17},
			"seekForwardSeconds":            map[string]interface{}{"type": "number", "label": "Skip Forward", "description": "Seconds to skip forward (default 30)", "step": 5, "min": 5, "max": 120, "order": 18},
			"seekBackwardSeconds":           map[string]interface{}{"type": "number", "label": "Skip Backward", "description": "Seconds to skip backward (default 10)", "step": 5, "min": 5, "max": 120, "order": 19},
			// Temporarily hidden: loading screen disabled across the board
			// "useLoadingScreen":          map[string]interface{}{"type": "boolean", "label": "Loading Screen", "description": "Show loading screen during playback init"},
			"forceAacTranscoding":         map[string]interface{}{"type": "boolean", "label": "Force AAC Audio Transcoding", "description": "Transcode AC3/EAC3/DTS surround audio to AAC. Enable this if using Bluetooth headphones, as they cannot decode surround codecs directly.", "order": 99},
			"autoPlayTrailersTV":          map[string]interface{}{"type": "boolean", "label": "Auto-Play Trailers (TV)", "description": "Replace backdrop artwork with playing trailer on TV details pages once loaded", "order": 100},
			"rewindOnResumeFromPause":     map[string]interface{}{"type": "number", "label": "Rewind on Unpause", "description": "Seconds to rewind when resuming from pause (default 0)", "step": 1, "min": 0, "max": 30},
			"rewindOnPlaybackStart":       map[string]interface{}{"type": "number", "label": "Rewind on Resume", "description": "Seconds to rewind when resuming from saved progress (default 0)", "step": 1, "min": 0, "max": 60},
			"disablePrequeue":             map[string]interface{}{"type": "boolean", "label": "Disable Prequeue", "description": "Disable automatic stream pre-loading when opening a details page. Streams will only be resolved when you press Play. Useful to reduce unnecessary backend load or API calls.", "order": 101},
			"prerollMode":                 map[string]interface{}{"type": "select", "label": "Pre-roll", "options": []map[string]string{{"value": "disabled", "label": "Disabled"}, {"value": "artwork", "label": "Artwork Rotation"}, {"value": "default", "label": "Server Default"}, {"value": "custom", "label": "Custom Upload"}}, "description": "Show rotating textless artwork until playback starts, or play a video pre-roll while native playback is prepared.", "order": 101.1},
			"prerollAssetId":              map[string]interface{}{"type": "text", "label": "Pre-roll Asset ID", "description": "Content hash returned by the pre-roll upload endpoint. Used only for Custom Upload.", "order": 101.2},
			"prerollMediaScope":           map[string]interface{}{"type": "select", "label": "Pre-roll Content", "options": []map[string]string{{"value": "all", "label": "All"}, {"value": "movies", "label": "Movies Only"}, {"value": "tv", "label": "TV Shows Only"}}, "description": "Choose which content types show the pre-roll.", "order": 101.3},
			"prerollSkipIfPrequeueReady":  map[string]interface{}{"type": "boolean", "label": "Skip Pre-roll When Ready", "description": "Skip the pre-roll when the selected stream is already prepared at playback start.", "order": 101.4},
			"streamMigrationEnabled":      map[string]interface{}{"type": "boolean", "label": "Stream Migration", "description": "When native playback repeatedly buffers or errors, prepare the next ranked stream in the background and switch to it.", "order": 102},
			"creditsDetectionEnabled":     map[string]interface{}{"type": "boolean", "label": "Credits Detection", "description": "Run on-device OCR near the end of eligible episodes to detect credits and show next-episode actions. Off by default — on low-powered devices such as original Android Fire Sticks this can cause crashes around 90% playback.", "order": 103},
			"creditsAutoSkip":             map[string]interface{}{"type": "boolean", "label": "Auto-Skip Credits", "description": "Automatically start the next episode after on-device credits detection fires.", "order": 104},
			"matchFrameRate":              map[string]interface{}{"type": "boolean", "label": "Match Frame Rate", "description": "On supported TV devices, request a display refresh rate that matches the video's frame rate during native playback.", "order": 105},
			"liveClosedCaptionExtraction": map[string]interface{}{"type": "boolean", "label": "Live Closed Captions", "description": "Extract embedded EIA-608 closed captions from live TV for on-screen display. Uses a lightweight bitstream extractor (ccextractor) when available, started only when captions are requested. Disable on low-power hosts if live TV still causes high CPU.", "order": 106},
			"maxResultsPerResolution":     map[string]interface{}{"type": "number", "label": "Max Results Per Resolution", "description": "Maximum number of results per resolution tier (0 = no limit)", "order": 107},
			"watchlistAutoRemoveMovies":   map[string]interface{}{"type": "select", "label": "Auto-Remove Movies from Watchlist", "options": []map[string]string{{"value": "off", "label": "Off"}, {"value": "watched", "label": "When Watched"}, {"value": "started", "label": "When Started"}}, "description": "Remove a movie from the watchlist when it is watched to completion, or as soon as playback starts.", "order": 107.6},
			"watchlistAutoRemoveShows":    map[string]interface{}{"type": "select", "label": "Auto-Remove Shows from Watchlist", "options": []map[string]string{{"value": "off", "label": "Off"}, {"value": "watched", "label": "When Watched"}, {"value": "started", "label": "When Started"}}, "description": "Remove a show from the watchlist once every aired non-special episode is watched, or as soon as any episode starts.", "order": 107.7},
			"scrobbleStartDelaySeconds":   map[string]interface{}{"type": "number", "label": "Scrobble Start Delay (Seconds)", "description": "Wait for this many seconds of active playback before sending real-time scrobble events. Paused and buffering time do not count. Set to 0 to start immediately.", "step": 1, "min": 0, "max": 3600, "order": 107.5},
			"thumbnails.enabled":          map[string]interface{}{"type": "boolean", "label": "Seek Preview Thumbnails", "description": "Generate seek-preview thumbnails during playback. Off by default to avoid extra provider and CPU load.", "order": 108, "group": "seekPreviewThumbnails", "groupLabel": "Seek Preview Thumbnails", "groupDescription": "Server-side thumbnail generation used by the playback scrubber.", "globalOnly": true},
			"thumbnails.workers":          map[string]interface{}{"type": "number", "label": "Thumbnail Workers", "description": "Concurrent ffmpeg thumbnail workers per generation pass. Default 1.", "step": 1, "min": 1, "max": 8, "order": 109, "group": "seekPreviewThumbnails", "groupLabel": "Seek Preview Thumbnails", "groupDescription": "Server-side thumbnail generation used by the playback scrubber.", "globalOnly": true},
			"thumbnails.seekrEnabled":     map[string]interface{}{"type": "boolean", "label": "Use Seekr First", "description": "Try Seekr before generating thumbnails. Requires seek preview thumbnails enabled; unavailable titles fall back to generation.", "order": 110, "group": "seekPreviewThumbnails", "groupLabel": "Seek Preview Thumbnails", "groupDescription": "Server-side thumbnail generation used by the playback scrubber.", "globalOnly": true},
			"thumbnails.seekrApiKey":      map[string]interface{}{"type": "password", "label": "Seekr API Key", "description": "Server-side API key for api.seekr.tv.", "order": 111, "group": "seekPreviewThumbnails", "groupLabel": "Seek Preview Thumbnails", "groupDescription": "Server-side thumbnail generation used by the playback scrubber.", "globalOnly": true},
			"youtubeProxyUrl":             map[string]interface{}{"type": "password", "label": "Proxy URL", "description": "Optional HTTP proxy for YouTube extraction and HLS playback. For Gluetun, use http://gluetun:8888.", "placeholder": "http://gluetun:8888", "order": 110, "group": "youtubeYTDLP", "groupLabel": "YouTube / yt-dlp", "groupDescription": "Server-side YouTube extraction settings used for trailers, YouTube video search, and HLS playback.", "globalOnly": true},
			"ytdlpCookies":                map[string]interface{}{"type": "file_upload", "label": "Cookies", "description": "Upload a Netscape-format cookies.txt file to help yt-dlp bypass YouTube restrictions on VPS/cloud servers. Export cookies from a browser where you are logged into YouTube using a browser extension like 'Get cookies.txt LOCALLY'.", "order": 111, "endpoint": "/admin/api/ytdlp-cookies", "accept": ".txt", "globalOnly": true, "group": "youtubeYTDLP", "groupLabel": "YouTube / yt-dlp", "groupDescription": "Server-side YouTube extraction settings used for trailers, YouTube video search, and HLS playback."},
		},
	},
	"homeShelves": map[string]interface{}{
		"label": "Home Screen",
		"icon":  "layout",
		"group": "experience",
		"order": 1,
		"fields": map[string]interface{}{
			"exploreCardPosition":             map[string]interface{}{"type": "select", "label": "Explore Card Position", "options": []string{"front", "end"}, "description": "Where the Explore card appears on shelves", "order": 1},
			"itemCap":                         map[string]interface{}{"type": "number", "label": "Shelf Item Cap", "description": "Max items shown per home shelf before the Explore card (default 20)", "order": 2, "step": 1, "min": 1, "max": 100},
			"excludeUpcomingFromContinue":     map[string]interface{}{"type": "boolean", "label": "Exclude Upcoming from Continue Watching", "description": "Move unreleased next-up episodes into My Upcoming instead of showing them in Continue Watching.", "order": 3},
			"homeShelfFocusModel":             map[string]interface{}{"type": "select", "label": "TV Shelf Focus Position", "options": []map[string]string{{"value": "left", "label": "Left"}, {"value": "center", "label": "Center"}, {"value": "right", "label": "Right"}}, "description": "Choose where the focused card sits horizontally while moving through TV home shelves.", "order": 3.5},
			"mobileTopShelfMode":              map[string]interface{}{"type": "select", "label": "Mobile Top Carousel", "options": []map[string]string{{"value": "default", "label": "Default"}, {"value": "disabled", "label": "Disabled"}, {"value": "shelf", "label": "Use Shelf"}}, "description": "Controls the top carousel on mobile home. Default preserves the current Top 10/fallback behavior.", "order": 4},
			"mobileTopShelfSourceId":          map[string]interface{}{"type": "select", "label": "Mobile Carousel Source", "optionsFrom": "homeShelves", "description": "Shelf shown in the mobile top carousel when Mobile Top Carousel is set to Use Shelf.", "order": 5, "showWhen": "mobileTopShelfMode=shelf"},
			"tvTopShelfMode":                  map[string]interface{}{"type": "select", "label": "TV Top Shelf", "options": []map[string]string{{"value": "default", "label": "Default"}, {"value": "disabled", "label": "Disabled"}, {"value": "shelf", "label": "Use Shelf"}}, "description": "Controls the first Top 10 shelf position on TV home.", "order": 6},
			"tvTopShelfSourceId":              map[string]interface{}{"type": "select", "label": "TV Top Shelf Source", "optionsFrom": "homeShelves", "description": "Shelf that replaces Top 10 on TV when TV Top Shelf is set to Use Shelf.", "order": 7, "showWhen": "tvTopShelfMode=shelf"},
			"disableTvLandscapeCardExpansion": map[string]interface{}{"type": "boolean", "label": "Disable TV Card Expansion", "description": "Keep portrait shelf cards from expanding into landscape layout when focused on TV home screens.", "order": 8},
			"homeShelfScale":                  map[string]interface{}{"type": "number", "label": "TV Shelf Scale", "description": "Scale TV home shelf headers, cards, card overlays, and hero text. Lower values fit more shelves on screen.", "order": 9, "step": 0.05, "min": 0.5, "max": 1.0},
			"homeHeroScale":                   map[string]interface{}{"type": "number", "label": "TV Hero Area Scale", "description": "Scale the upper TV hero region and top-right hero artwork. Lower values move shelves higher.", "order": 10, "step": 0.05, "min": 0.5, "max": 1.0},
		},
	},
	"homeShelves.shelves": map[string]interface{}{
		"label":    "Shelf Configuration",
		"icon":     "list",
		"is_array": true,
		"parent":   "homeShelves",
		"key":      "shelves",
		"fields": map[string]interface{}{
			"name":    map[string]interface{}{"type": "text", "label": "Name", "description": "Display name", "order": 0},
			"enabled": map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Show this shelf", "order": 1},
			"type": map[string]interface{}{
				"type":        "select",
				"label":       "Type",
				"options":     []string{"builtin", "mdblist", "stremio", "tmdb", "trakt", "simkl", "letterboxd", "genre", "decade", "collection-hub", "library"},
				"description": "Shelf type (built-in, TMDB, external list, collection hub, or configured media library)",
				"order":       2,
			},
			"libraryId": map[string]interface{}{
				"type":        "text",
				"label":       "Media Library",
				"description": "Configured local, Plex, or Jellyfin library ID",
				"showWhen":    "type=library",
				"order":       3,
			},
			"listUrl": map[string]interface{}{
				"type":        "text",
				"label":       "MDBList URL",
				"description": "Format: https://mdblist.com/lists/{username}/{list-name}/json",
				"showWhen":    "type=mdblist",
				"order":       3,
			},
			"tmdbSourceType": map[string]interface{}{
				"type":        "select",
				"label":       "TMDB Source Type",
				"options":     []string{"public-list", "production-company", "network", "movie-collection", "person-credits", "director-credits", "custom-discover"},
				"description": "TMDB source-builder type",
				"showWhen":    "type=tmdb",
				"order":       3,
			},
			"tmdbSourceId":   map[string]interface{}{"type": "text", "label": "TMDB Source ID", "showWhen": "type=tmdb", "order": 4},
			"tmdbSourceName": map[string]interface{}{"type": "text", "label": "TMDB Source Name", "showWhen": "type=tmdb", "order": 5},
			"tmdbMediaType": map[string]interface{}{
				"type":     "select",
				"label":    "TMDB Media Type",
				"options":  []string{"movie", "tv", "all"},
				"showWhen": "type=tmdb",
				"order":    6,
			},
			"tmdbDiscoverQuery": map[string]interface{}{"type": "text", "label": "TMDB Custom Filters", "showWhen": "type=tmdb", "order": 7},
			"limit": map[string]interface{}{
				"type":        "number",
				"label":       "Item Limit",
				"description": "Max items to return (0 = unlimited)",
				"showWhen":    "type=mdblist",
				"order":       4,
				"min":         0,
				"max":         500,
			},
			"sort": map[string]interface{}{
				"type":        "select",
				"label":       "Sort",
				"description": "Shelf-specific sort mode. TMDB shelves support ascending and descending popularity, rating, release date, and title.",
				"options": []string{
					"air-date-asc", "air-date-desc", "recently-watched", "title",
					"original", "popularity.desc", "popularity.asc", "vote_average.desc", "vote_average.asc",
					"release_date.desc", "release_date.asc", "title.asc", "title.desc",
				},
				"order": 5,
			},
		},
	},
	"clientUI": map[string]interface{}{
		"label":       "App Interface Defaults",
		"icon":        "layout",
		"group":       "experience",
		"order":       3,
		"description": "Defaults for native app UI preferences. Each person inherits these unless they change them; devices can still override locally. Leave blank to use the app default.",
		"fields": map[string]interface{}{
			"navigationTabOrder":     map[string]interface{}{"type": "tags", "label": "Navigation Tab Order", "description": "Menu items in the order shown. Leave empty for the app's default order.", "order": 0},
			"menuStyle":              map[string]interface{}{"type": "select", "label": "Menu Style", "description": "Where the main menu sits in the apps.", "order": 1, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "top", "label": "Top bar"}, {"value": "side", "label": "Side menu"}}},
			"autoSwitchSources":      map[string]interface{}{"type": "boolean", "label": "Auto-Switch Sources", "description": "Automatically switch to another source when playback fails.", "order": 2},
			"sportsSpoilerMode":      map[string]interface{}{"type": "select", "label": "Sports Spoiler Mode", "description": "Whether sports scores are shown before you watch.", "order": 3, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "show", "label": "Show scores"}, {"value": "hide", "label": "Hide scores"}}},
			"homeLogoScale":          map[string]interface{}{"type": "number", "label": "Home Logo Scale", "description": "Scale of title logos on the home hero (0.5-1.5, default 1.0).", "order": 4, "step": 0.05, "min": 0.5, "max": 1.5},
			"detailsLogoScale":       map[string]interface{}{"type": "number", "label": "Details Logo Scale", "description": "Scale of title logos on details pages (0.5-1.5, default 1.0).", "order": 5, "step": 0.05, "min": 0.5, "max": 1.5},
			"cardText":               map[string]interface{}{"type": "select", "label": "Card Text", "description": "Where titles are shown on poster and landscape cards.", "order": 6, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "below", "label": "Below the card"}, {"value": "overlay", "label": "On the card"}, {"value": "overlayWide", "label": "On the card (wide)"}, {"value": "off", "label": "Off"}}},
			"heroTextSize":           map[string]interface{}{"type": "select", "label": "Hero Text Size", "description": "Size of the title and details in the home hero.", "order": 7, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "small", "label": "Small"}, {"value": "medium", "label": "Medium"}, {"value": "large", "label": "Large"}}},
			"expandedCardInfo":       map[string]interface{}{"type": "boolean", "label": "Expanded Card Info", "description": "Show extra info on expanded cards.", "order": 8},
			"animateExpansion":       map[string]interface{}{"type": "boolean", "label": "Animate Expansion", "description": "Animate card expansion on focus.", "order": 9},
			"viewSwitcher":           map[string]interface{}{"type": "boolean", "label": "View Switcher", "description": "Show the home view switcher.", "order": 10},
			"focusedInfo":            map[string]interface{}{"type": "boolean", "label": "Focused Info", "description": "Show info for the focused card.", "order": 11},
			"shelfTransition":        map[string]interface{}{"type": "select", "label": "Shelf Transition", "description": "How the home hero changes as you move between shelves.", "order": 12, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "slide", "label": "Slide"}, {"value": "swap", "label": "Swap"}}},
			"peekNextRow":            map[string]interface{}{"type": "boolean", "label": "Peek Next Row", "description": "Show a glimpse of the next shelf row.", "order": 13},
			"defaultHomeViewId":      map[string]interface{}{"type": "text", "label": "Default Home View", "description": "The home view the apps open on. Leave blank for the app default.", "order": 14, "maxLength": 64},
			"gridCardSize":           map[string]interface{}{"type": "select", "label": "Grid Card Size", "description": "Card size in grid views such as lists and search.", "order": 15, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "small", "label": "Small"}, {"value": "medium", "label": "Medium"}, {"value": "large", "label": "Large"}, {"value": "extraLarge", "label": "Extra large"}}},
			"detailsButtonsInMore":   map[string]interface{}{"type": "tags", "label": "Details Buttons in More", "description": "Details page buttons moved into the More menu.", "order": 16},
			"detailsQualityToRow":    map[string]interface{}{"type": "boolean", "label": "Details Quality in Row", "description": "Show quality info in the details button row.", "order": 17},
			"liveGuidePreview":       map[string]interface{}{"type": "select", "label": "Live Guide Preview", "description": "Preview size in the live TV guide.", "order": 18, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "off", "label": "Off"}, {"value": "small", "label": "Small"}, {"value": "large", "label": "Large"}, {"value": "largest", "label": "Largest"}}},
			"liveGuideModeTV":        map[string]interface{}{"type": "select", "label": "Live Guide Mode (TV)", "description": "Whether Live TV opens on the guide or the channel list on TV.", "order": 19, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "guide", "label": "Guide"}, {"value": "channels", "label": "Channels"}}},
			"liveGuideModeMobile":    map[string]interface{}{"type": "select", "label": "Live Guide Mode (Mobile)", "description": "Whether Live TV opens on the guide or the channel list on phones.", "order": 20, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "guide", "label": "Guide"}, {"value": "channels", "label": "Channels"}}},
			"showClock":              map[string]interface{}{"type": "boolean", "label": "Show Clock", "description": "Show a clock in the app chrome.", "order": 21},
			"downloadsDeleteWatched": map[string]interface{}{"type": "boolean", "label": "Delete Watched Downloads", "description": "Delete downloads after they are watched.", "order": 22},
			"playerBackgroundAudio":  map[string]interface{}{"type": "boolean", "label": "Background Audio", "description": "Keep playing audio when the app is in the background.", "order": 23},
			"mobileListsKind":        map[string]interface{}{"type": "text", "label": "Mobile Lists Kind", "description": "Which lists view phones open on. Leave blank for the app default.", "order": 24, "maxLength": 64},
			"mobileFilmographySort":  map[string]interface{}{"type": "select", "label": "Mobile Filmography Sort", "description": "Order of a person's films and shows on phones.", "order": 25, "options": []map[string]string{{"value": "", "label": "App default"}, {"value": "popular", "label": "Most popular"}, {"value": "chronological", "label": "Newest first"}}},
		},
	},
	"display": map[string]interface{}{
		"label": "Appearance & Branding",
		"icon":  "eye",
		"group": "experience",
		"order": 2,
		"fields": map[string]interface{}{
			"badgeVisibility": map[string]interface{}{
				"type":        "checkboxes",
				"label":       "Badge Visibility",
				"description": "Choose which badges to display on media cards",
				"order":       0,
				"options": []map[string]interface{}{
					{"value": "watchProgress", "label": "Watch Progress"},
					{"value": "releaseStatus", "label": "Release Status"},
					{"value": "watchState", "label": "Watch State"},
					{"value": "unwatchedCount", "label": "Unwatched Episode Count"},
				},
			},
			"navigationTabVisibility": map[string]interface{}{
				"type":        "checkboxes",
				"label":       "Navigation Items",
				"description": "Choose which drawer and tab-bar items are visible for this scope. Items retain their platform-defined order. Selecting none restores the default items. Defaults are Home, Watchlist, Search, Discovery, Profiles, and Settings. All other destinations are opt-in. Admin is web only.",
				"order":       1,
				"optionsFrom": "navigationTabs",
				"options": []map[string]interface{}{
					{"value": "home", "label": "Home"},
					{"value": "movies", "label": "Movies"},
					{"value": "shows", "label": "Shows"},
					{"value": "watchlist", "label": "Watchlist"},
					{"value": "search", "label": "Search"},
					{"value": "lists", "label": "Discovery"},
					{"value": "calendar", "label": "Calendar"},
					{"value": "recordings", "label": "Recordings"},
					{"value": "live", "label": "Live"},
					{"value": "sports", "label": "Sports Hub"},
					{"value": "profiles", "label": "Profiles"},
					{"value": "downloads", "label": "Downloads"},
					{"value": "settings", "label": "Settings"},
					{"value": "admin", "label": "Admin (web only)"},
				},
			},
			"watchStateIconStyle": map[string]interface{}{
				"type":        "select",
				"label":       "Badge Icon Style",
				"description": "Color style for watch state and release status icons on media cards",
				"order":       2,
				"options": []map[string]interface{}{
					{"value": "colored", "label": "Colored"},
					{"value": "white", "label": "White"},
				},
			},
			"hideWatched": map[string]interface{}{
				"type":        "boolean",
				"label":       "Hide Watched Content",
				"description": "Filter out fully watched movies and TV shows from trending shelves and custom lists on the home page",
				"order":       3,
			},
			"alwaysShowProfileSelector": map[string]interface{}{
				"type":        "boolean",
				"label":       "Always Show Profile Selector",
				"description": "Show the profile selector when the app is opened or returns from background",
				"order":       4,
			},
			"includeUnreleasedMoviesInLists":   map[string]interface{}{"type": "boolean", "label": "Include Unreleased Movies in Lists", "description": "Show upcoming and unreleased movies in shelves, watchlist/list responses, and discovery list results.", "order": 5},
			"includeUnreleasedShowsInLists":    map[string]interface{}{"type": "boolean", "label": "Include Unreleased Shows in Lists", "description": "Show shows with no aired episodes in shelves, watchlist/list responses, and discovery list results.", "order": 6},
			"includeUnreleasedMoviesInSearch":  map[string]interface{}{"type": "boolean", "label": "Include Unreleased Movies in Search", "description": "Show upcoming and unreleased movies in metadata search results.", "order": 7},
			"includeUnreleasedShowsInSearch":   map[string]interface{}{"type": "boolean", "label": "Include Unreleased Shows in Search", "description": "Show shows with no aired episodes in metadata search results.", "order": 8},
			"bypassFilteringForAioStreamsOnly": map[string]interface{}{"type": "boolean", "label": "Bypass Filtering for AIOStreams Only", "description": "Skip mediastorm filtering/ranking when AIOStreams is the only active search source (use AIOStreams' own ranking). In hybrid mode, the bypass applies only when no Usenet indexers are enabled.", "order": 9},
			"showParsedBadges":                 map[string]interface{}{"type": "boolean", "label": "Show Parsed Metadata Badges", "description": "Show parsed quality badges (resolution, codec, HDR, audio) instead of raw release titles in manual source selection", "order": 10},
			"showStreamSourceInfo":             map[string]interface{}{"type": "boolean", "label": "Show Stream Source Information", "description": "Show source service and debrid provider information on details, manual selection, and player information surfaces.", "order": 10.1},
			"enableAnimations":                 map[string]interface{}{"type": "boolean", "label": "Enable Application Animations", "description": "Animate application scrolling, transitions, and interface motion. Hero art panning remains controlled separately.", "order": 17},
			"enableHeroArtPanning":             map[string]interface{}{"type": "boolean", "label": "Enable Hero Art Panning", "description": "Animate hero artwork with a slow pan and zoom effect on TV platforms.", "order": 18},
			"enableHeroArtRotation":            map[string]interface{}{"type": "boolean", "label": "Enable Hero Art Rotation", "description": "Cycle through alternate hero artwork on TV platforms.", "order": 19},
			"hideContinueWatchingHeroMetadata": map[string]interface{}{"type": "boolean", "label": "Hide Continue Watching Hero Details", "description": "Keep the logo but hide year and overview text in the Continue Watching hero on TV platforms.", "order": 20},
			"moveDetailsRatingsToMetadata":     map[string]interface{}{"type": "boolean", "label": "Move Details Ratings Up", "description": "Move ratings from beneath the poster back to the title and genre metadata area on TV platforms. Ratings also move up automatically when the poster is hidden.", "order": 21},
			"hideDetailsPoster":                map[string]interface{}{"type": "boolean", "label": "Hide Details Poster", "description": "Hide the bottom-right poster on the Details page on TV platforms. Ratings automatically move to the title metadata area.", "order": 22},
			"showDetailsPrequeueFilename":      map[string]interface{}{"type": "boolean", "label": "Show Details Filename", "description": "Show the prequeued release filename beneath the Details button row on the native TV apps (a loading state while a source is found).", "order": 22.1},
			"showDetailsSelectedTracks":        map[string]interface{}{"type": "boolean", "label": "Show Details Selected Tracks", "description": "Show the audio and subtitle tracks playback will use beneath the Details button row on the native TV apps.", "order": 22.3},
			"hideTvDrawerRail":                 map[string]interface{}{"type": "boolean", "label": "Hide TV Drawer Rail", "description": "Fully hide the collapsed left navigation rail on TV platforms instead of leaving its icons peeking out. The drawer still opens normally.", "order": 23},
			"simpleMode":                       map[string]interface{}{"type": "boolean", "label": "M.O.M. Mode™", "description": "Minimal Options for MediaStorm: reduce the frontend to essential browsing, watchlist, Live TV, profile, and playback choices.", "order": 24},
			"simpleModeHomeShelves": map[string]interface{}{
				"type":        "ordered-multiselect",
				"label":       "M.O.M. Mode™ Home Shelves",
				"description": "Choose which configured home shelves appear in M.O.M. Mode™ and the order they are shown. Only shelves already present in Home Screen configuration can be selected.",
				"order":       24.1,
				"optionsFrom": "homeShelves",
			},
			"disableTvHomeCardDimming":                     map[string]interface{}{"type": "boolean", "label": "Keep TV Home Cards Visible", "description": "Keep cards after the focused card fully visible instead of dimming them on TV home shelves.", "order": 25},
			"showSeriesBackdropForMissingEpisodeArt":       map[string]interface{}{"type": "boolean", "label": "Show Series Art for Missing Episode Art", "description": "Use dimmed landscape art from the show when an episode has no thumbnail, including episodes that have not aired yet.", "order": 26},
			"blurUnwatchedEpisodeThumbnails":               map[string]interface{}{"type": "boolean", "label": "Blur Unwatched Episode Thumbnails", "description": "Blur episode thumbnails on the Details page until the episode has been watched.", "order": 27},
			"blurUnwatchedEpisodeThumbnailsIncludeCurrent": map[string]interface{}{"type": "boolean", "label": "Blur Current Episode Thumbnail", "description": "Also blur the currently selected episode thumbnail when it is unwatched.", "order": 28},
			"blurUnwatchedEpisodeOverviews":                map[string]interface{}{"type": "boolean", "label": "Blur Unwatched Episode Overview", "description": "Blur episode overview text on the Details page until the episode has been watched.", "order": 29},
			"blurUnwatchedEpisodeOverviewsIncludeCurrent":  map[string]interface{}{"type": "boolean", "label": "Blur Current Episode Overview", "description": "Also blur the currently selected episode overview when it is unwatched.", "order": 30},
			"appLanguage": map[string]interface{}{
				"type":        "select",
				"label":       "App Language",
				"description": "Language for the app UI. Defaults to the device locale unless you choose an override here.",
				"order":       11,
				"options": []map[string]interface{}{
					{"value": "", "label": "Device Default"},
					{"value": "en", "label": "English"},
					{"value": "fr", "label": "Français"},
				},
			},
			"appearance.fontScale": map[string]interface{}{
				"type":        "number",
				"label":       "App Font Scale",
				"description": "Scales app UI text. 1.0 is default.",
				"order":       9,
				"step":        0.05,
				"min":         0.1,
				"max":         2.0,
			},
			"appearance.accentColor": map[string]interface{}{
				"type":        "color",
				"label":       "Accent Color",
				"description": "Accent color for every app (tvOS, iOS, Android TV, Android and the /watch web app), as #RRGGBB. Empty uses the native apps' default soft grey (#C7CAD6).",
				"order":       10,
			},
			"appearance.textColor": map[string]interface{}{
				"type":        "color",
				"label":       "Primary Text Color",
				"description": "Primary app text color as #RRGGBB.",
				"order":       11,
			},
			"appearance.secondaryTextColor": map[string]interface{}{
				"type":        "color",
				"label":       "Secondary Text Color",
				"description": "Secondary/muted app text color as #RRGGBB.",
				"order":       12,
			},
			"appearance.backgroundColor": map[string]interface{}{
				"type":        "color",
				"label":       "Page Background Color",
				"description": "Default app page background color as #RRGGBB.",
				"order":       13,
			},
			"appearance.modalBackgroundColor": map[string]interface{}{
				"type":        "color",
				"label":       "Modal Background Color",
				"description": "Default modal and elevated panel background color as #RRGGBB.",
				"order":       14,
			},
			"appearance.buttonStyle": map[string]interface{}{
				"type":        "select",
				"label":       "Button Style",
				"description": "Default style for shared app buttons.",
				"order":       15,
				"options": []map[string]interface{}{
					{"value": "soft", "label": "Soft"},
					{"value": "outlined", "label": "Outlined"},
					{"value": "filled", "label": "Filled"},
				},
			},
			"appearance.buttonRadius": map[string]interface{}{
				"type":        "select",
				"label":       "Button Shape",
				"description": "Default corner shape for shared app buttons.",
				"order":       16,
				"options": []map[string]interface{}{
					{"value": "square", "label": "Square"},
					{"value": "rounded", "label": "Rounded"},
					{"value": "pill", "label": "Pill"},
				},
			},
			"appearance.highContrast": map[string]interface{}{
				"type":        "boolean",
				"label":       "High Contrast",
				"description": "Strengthen text, borders, and surface contrast.",
				"order":       17,
			},
			"appearance.reduceOverlays": map[string]interface{}{
				"type":        "boolean",
				"label":       "Reduce Translucent Overlays",
				"description": "Prefer flatter, less translucent overlay surfaces.",
				"order":       18,
			},
			"branding.wizard": map[string]interface{}{
				"type":        "branding_wizard",
				"label":       "Branding Image Wizard",
				"description": "Upload one source image, crop it for each app branding surface, then apply all images at once.",
				"order":       29,
				"globalOnly":  true,
			},
			"branding.homeTvImageUrl": map[string]interface{}{
				"type":        "text",
				"label":       "TV Home Branding Image URL",
				"description": "Image shown behind the Explore card on TV. Recommended: 2330x1000 JPG/PNG, or another 2.33:1 TV-safe crop.",
				"order":       30,
			},
			"branding.homeTvImageUpload": map[string]interface{}{
				"type":        "file_upload",
				"label":       "Upload TV Home Branding Image",
				"description": "Uploads a JPG/PNG and fills TV Home Branding Image URL. Recommended: 2330x1000.",
				"order":       31,
				"endpoint":    "/admin/api/settings/branding/home-tv/image",
				"accept":      "image/png,image/jpeg",
				"fieldName":   "image",
				"successText": "Branding image uploaded",
				"deleteText":  "Branding image removed",
				"settingPath": "branding.homeTvImageUrl",
				"globalOnly":  true,
			},
			"branding.homeMobileLogoUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Mobile Home Logo URL",
				"description": "Logo/image shown at the top of the mobile home carousel. Recommended: 1280x768 to match the bundled default.",
				"order":       32,
			},
			"branding.homeMobileLogoUpload": map[string]interface{}{
				"type":        "file_upload",
				"label":       "Upload Mobile Home Logo",
				"description": "Uploads a JPG/PNG and fills Mobile Home Logo URL. Recommended: 1280x768.",
				"order":       33,
				"endpoint":    "/admin/api/settings/branding/home-mobile-logo/image",
				"accept":      "image/png,image/jpeg",
				"fieldName":   "image",
				"successText": "Mobile logo uploaded",
				"deleteText":  "Mobile logo removed",
				"settingPath": "branding.homeMobileLogoUrl",
				"globalOnly":  true,
			},
			"branding.settingsTvImageUrl": map[string]interface{}{
				"type":        "text",
				"label":       "TV Settings Branding Image URL",
				"description": "Image shown in the TV settings background. Recommended: 1200x1200 square JPG/PNG.",
				"order":       34,
			},
			"branding.settingsTvImageUpload": map[string]interface{}{
				"type":        "file_upload",
				"label":       "Upload TV Settings Branding Image",
				"description": "Uploads a JPG/PNG and fills TV Settings Branding Image URL. Recommended: 1200x1200.",
				"order":       35,
				"endpoint":    "/admin/api/settings/branding/settings-tv/image",
				"accept":      "image/png,image/jpeg",
				"fieldName":   "image",
				"successText": "Settings image uploaded",
				"deleteText":  "Settings image removed",
				"settingPath": "branding.settingsTvImageUrl",
				"globalOnly":  true,
			},
			"branding.webIconUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Web Icon URL",
				"description": "Icon used for the admin/account web UI favicon and navbar. Recommended: 256x256 square PNG.",
				"order":       36,
			},
			"branding.webIconUpload": map[string]interface{}{
				"type":        "file_upload",
				"label":       "Upload Web Icon",
				"description": "Uploads a JPG/PNG and fills Web Icon URL. Recommended: 256x256.",
				"order":       37,
				"endpoint":    "/admin/api/settings/branding/web-icon/image",
				"accept":      "image/png,image/jpeg",
				"fieldName":   "image",
				"successText": "Web icon uploaded",
				"deleteText":  "Web icon removed",
				"settingPath": "branding.webIconUrl",
				"globalOnly":  true,
			},
			"branding.loadingLogoUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Loading Logo URL",
				"description": "Optional logo shown on the in-app loading overlay instead of animated letters. Recommended: 800x320 transparent PNG or wide JPG/PNG.",
				"order":       38,
			},
			"branding.loadingLogoUpload": map[string]interface{}{
				"type":        "file_upload",
				"label":       "Upload Loading Logo",
				"description": "Uploads a JPG/PNG and fills Loading Logo URL. Recommended: 800x320.",
				"order":       39,
				"endpoint":    "/admin/api/settings/branding/loading-logo/image",
				"accept":      "image/png,image/jpeg",
				"fieldName":   "image",
				"successText": "Loading logo uploaded",
				"deleteText":  "Loading logo removed",
				"settingPath": "branding.loadingLogoUrl",
				"globalOnly":  true,
			},
		},
	},
	"metadata": map[string]interface{}{
		"label":    "Movie & Show Information",
		"icon":     "film",
		"group":    "services",
		"order":    0,
		"testable": true,
		"fields": map[string]interface{}{
			"tvdbApiKey": map[string]interface{}{"type": "password", "label": "TVDB API Key (Optional)", "description": "Adds alternate episode orders, precise broadcast times, and extra aliases, artwork, and trailers", "globalOnly": true},
			"tmdbApiKey": map[string]interface{}{"type": "password", "label": "TMDB API Key", "description": "Required baseline movie and show metadata provider", "globalOnly": true},
			"aiProvider": map[string]interface{}{
				"type":        "select",
				"label":       "AI Provider",
				"description": "Provider used for AI-powered recommendations",
				"order":       2,
				"globalOnly":  true,
				"options": []map[string]interface{}{
					{"value": "", "label": "Disabled"},
					{"value": "gemini", "label": "Gemini"},
					{"value": "openai", "label": "OpenAI / ChatGPT API"},
					{"value": "anthropic", "label": "Anthropic Claude"},
					{"value": "openrouter", "label": "OpenRouter"},
					{"value": "nanogpt", "label": "NanoGPT"},
					{"value": "linkapi", "label": "LinkAPI"},
					{"value": "ollama", "label": "Ollama (self-hosted)"},
				},
			},
			"aiApiKey":  map[string]interface{}{"type": "password", "label": "AI API Key", "description": "API key for the selected AI provider. Optional for Ollama; only needed for an authenticated proxy.", "order": 3, "globalOnly": true},
			"aiModel":   map[string]interface{}{"type": "text", "label": "AI Model", "description": "Required for Ollama: enter an installed model name. Other providers can use their default model.", "order": 4, "globalOnly": true},
			"aiBaseUrl": map[string]interface{}{"type": "text", "label": "AI Base URL", "description": "Ollama: server address reached from the backend (default http://localhost:11434/v1). In Docker, use a reachable host or service address. Other providers: optional base URL override.", "order": 5, "globalOnly": true},
			"allowAdultSearch": map[string]interface{}{
				"type":        "boolean",
				"label":       "Allow Adult Search Results",
				"description": "Permit adult titles in search results. Disabled by default for all profiles.",
				"order":       6,
				"globalOnly":  true,
			},
			"language": map[string]interface{}{
				"type":        "checkboxes",
				"label":       "Metadata Languages",
				"description": "Languages profiles can choose for titles, descriptions, episode names, and alternate-title search priority. Each profile uses its selected language; enabling several languages does not search all of them.",
				"order":       7,
				"globalOnly":  true,
				"options": []map[string]interface{}{
					{"value": "eng", "label": "English"},
					{"value": "spa", "label": "Spanish (Espa\u00f1ol)"},
					{"value": "fra", "label": "French (Fran\u00e7ais)"},
					{"value": "deu", "label": "German (Deutsch)"},
					{"value": "ita", "label": "Italian (Italiano)"},
					{"value": "por", "label": "Portuguese (Portugu\u00eas)"},
					{"value": "nld", "label": "Dutch (Nederlands)"},
					{"value": "rus", "label": "Russian (\u0420\u0443\u0441\u0441\u043a\u0438\u0439)"},
					{"value": "jpn", "label": "Japanese (\u65e5\u672c\u8a9e)"},
					{"value": "kor", "label": "Korean (\ud55c\uad6d\uc5b4)"},
					{"value": "zho", "label": "Chinese (\u4e2d\u6587)"},
					{"value": "ara", "label": "Arabic (\u0627\u0644\u0639\u0631\u0628\u064a\u0629)"},
					{"value": "hin", "label": "Hindi (\u0939\u093f\u0928\u094d\u0926\u0940)"},
					{"value": "swe", "label": "Swedish (Svenska)"},
					{"value": "nor", "label": "Norwegian (Norsk)"},
					{"value": "dan", "label": "Danish (Dansk)"},
					{"value": "fin", "label": "Finnish (Suomi)"},
					{"value": "pol", "label": "Polish (Polski)"},
					{"value": "tur", "label": "Turkish (T\u00fcrk\u00e7e)"},
					{"value": "heb", "label": "Hebrew (\u05e2\u05d1\u05e8\u05d9\u05ea)"},
					{"value": "ces", "label": "Czech (\u010ce\u0161tina)"},
					{"value": "hun", "label": "Hungarian (Magyar)"},
					{"value": "ron", "label": "Romanian (Rom\u00e2n\u0103)"},
					{"value": "tha", "label": "Thai (\u0e44\u0e17\u0e22)"},
					{"value": "vie", "label": "Vietnamese (Ti\u1ebfng Vi\u1ec7t)"},
				},
			},
			"primaryLanguage": map[string]interface{}{
				"type":        "select",
				"label":       "Primary Metadata Language",
				"description": "Controls displayed metadata and release-title searches. Searches include English plus the profile's selected language when available: for example, Moana and Vaiana for Polish. Matching names are searched once. Profiles can override this default. Preferred audio language controls language ranking; subtitle preferences are separate under Playback.",
				"order":       8,
				"optionsFrom": "metadataLanguages",
			},
		},
	},
	"cache": map[string]interface{}{
		"label":  "Cache",
		"icon":   "database",
		"group":  "services",
		"order":  99,
		"hidden": true,
		"fields": map[string]interface{}{
			"directory":        map[string]interface{}{"type": "text", "label": "Directory", "description": "Cache directory path"},
			"metadataTtlHours": map[string]interface{}{"type": "number", "label": "Metadata TTL (hours)", "description": "Metadata cache duration"},
		},
	},
	"import": map[string]interface{}{
		"label":  "Import Settings",
		"icon":   "upload",
		"group":  "services",
		"order":  99,
		"hidden": true,
		"fields": map[string]interface{}{
			"rarMaxWorkers":     map[string]interface{}{"type": "number", "label": "RAR Max Workers", "description": "Maximum RAR extraction workers"},
			"rarMaxCacheSizeMb": map[string]interface{}{"type": "number", "label": "RAR Cache Size (MB)", "description": "RAR cache size"},
			"rarMaxMemoryGB":    map[string]interface{}{"type": "number", "label": "RAR Max Memory (GB)", "description": "Maximum memory for RAR operations"},
		},
	},
	"transmux": map[string]interface{}{
		"label":       "Web Player Video",
		"icon":        "film",
		"group":       "server",
		"order":       2,
		"description": "Controls server-side FFmpeg video encoding for playback. Changes apply to the next playback session.",
		"fields": map[string]interface{}{
			"disableVideoTranscoding": map[string]interface{}{
				"type":        "boolean",
				"label":       "Disable Video Transcoding",
				"description": "Never re-encode video, for any app or player (web player, native apps, Jellyfin apps, Live TV). Video is always copied, even when the player cannot decode it (it may then play without picture), and playback that needs an encode does not start: Chromecast, DLNA renderers that want H.264. YouTube trailers are still encoded. Live TV channels keep their own video; browsers still get AAC audio. Audio conversion is not affected. Jellyfin apps follow Jellyfin Bridge → Playback → Disable Video Transcoding, which inherits this setting unless set to On or Off there.",
				"order":       -2,
				"globalOnly":  true,
			},
			"disableAudioTranscoding": map[string]interface{}{
				"type":        "boolean",
				"label":       "Disable Audio Transcoding",
				"description": "Never convert audio, for any app or player; this also overrides Force AAC Transcoding. Every track is copied as it is; tracks the player cannot decode (e.g. TrueHD, DTS or E-AC-3 in a browser) then play silently, and DLNA renderers that want AC-3 do not play. Exceptions: Chromecast keeps AAC (receivers decode few surround codecs), Blu-ray/DVD PCM is converted in HLS (no segment format holds it), and Live TV with rewind (timeshift) keeps converting to stereo AAC: a channel's audio changes between programmes, and one rewindable stream must not change codec. A Live TV channel whose audio the stream format cannot hold (e.g. LATM AAC in fragmented MP4) does not play. Jellyfin apps follow Jellyfin Bridge → Playback → Disable Audio Transcoding, which inherits this setting unless set to On or Off there.",
				"order":       -1,
				"globalOnly":  true,
			},
			"avoidVideoTranscoding": map[string]interface{}{
				"type":        "boolean",
				"label":       "Avoid Video Transcoding",
				"description": "Prefer the best-ranked release whose video the player plays as it is (codec, HDR or Dolby Vision it supports) over one whose video would have to be transcoded. When none fits, the best release is transcoded. With Disable Video Transcoding on, releases the player cannot play are always skipped. Applies to the web player and, unless set there, to Jellyfin apps (Jellyfin Bridge → Playback → Avoid Video Transcoding).",
				"order":       0,
				"globalOnly":  true,
			},
			"enabled":          map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Enable video transmuxing for HLS streaming", "hidden": true},
			"ffmpegPath":       map[string]interface{}{"type": "text", "label": "FFmpeg Binary Path", "description": "FFmpeg executable used for web player probing and transcoding. Changes require a backend restart.", "order": 1, "globalOnly": true},
			"ffprobePath":      map[string]interface{}{"type": "text", "label": "FFprobe Binary Path", "description": "FFprobe executable used to inspect media streams. Changes require a backend restart.", "order": 2, "globalOnly": true},
			"hlsTempDirectory": map[string]interface{}{"type": "text", "label": "HLS Temp Directory", "description": "Directory for HLS segment storage (default: /tmp/novastream-hls)", "hidden": true},
			"hardwareAcceleration": map[string]interface{}{
				"type":  "select",
				"label": "Web Player Encoder",
				"options": []map[string]string{
					{"value": "auto", "label": "Auto Detect"},
					{"value": "none", "label": "Software (libx264)"},
					{"value": "nvenc", "label": "NVIDIA NVENC"},
					{"value": "qsv", "label": "Intel Quick Sync"},
					{"value": "vaapi", "label": "VAAPI"},
					{"value": "videotoolbox", "label": "Apple VideoToolbox"},
				},
				"description": "Selects server-side H.264 encoding for playback.html. Auto Detect probes real encodes and falls back to software. Docker requires device passthrough such as /dev/dri for Quick Sync/VAAPI or the NVIDIA container runtime for NVENC.",
				"order":       0,
				"globalOnly":  true,
			},
		},
	},
	"subtitles": map[string]interface{}{
		"label":    "Subtitle Services",
		"icon":     "key",
		"group":    "services",
		"order":    2,
		"testable": true,
		"fields": map[string]interface{}{
			"openSubtitlesUsername": map[string]interface{}{"type": "text", "label": "OpenSubtitles Username", "description": "OpenSubtitles.com username (optional, enables OpenSubtitles results)", "order": 0},
			"openSubtitlesPassword": map[string]interface{}{"type": "password", "label": "OpenSubtitles Password", "description": "OpenSubtitles.com password", "order": 1},
			"subdlApiKey":           map[string]interface{}{"type": "password", "label": "SubDL API Key", "description": "SubDL API key (enables SubDL subtitle search and downloads)", "order": 2},
			"subsourceApiKey":       map[string]interface{}{"type": "password", "label": "SubSource API Key", "description": "SubSource API key (enables SubSource subtitle search and downloads)", "order": 3},
			"enableTranslatedSubs":  map[string]interface{}{"type": "boolean", "label": "Enable Translated Subtitles", "description": "Allow automatic translation of embedded English subtitles into the preferred subtitle language", "order": 4},
		},
	},
	"mdblist": map[string]interface{}{
		"label":    "MDBList",
		"icon":     "star",
		"group":    "services",
		"order":    1,
		"testable": true,
		"fields": map[string]interface{}{
			"enabled": map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Enable MDBList integration for aggregated ratings (Rotten Tomatoes, IMDB, etc.)", "order": 0},
			"apiKey":  map[string]interface{}{"type": "password", "label": "API Key (Ratings)", "description": "Global MDBList API key for ratings display. For scrobbling, add MDBList accounts in Tools.", "order": 1},
			"enabledRatings": map[string]interface{}{
				"type":        "checkboxes",
				"label":       "Rating Sources",
				"description": "Select which rating sources to display",
				"order":       2,
				"options": []map[string]interface{}{
					{"value": "imdb", "label": "IMDB"},
					{"value": "tmdb", "label": "TMDB"},
					{"value": "trakt", "label": "Trakt"},
					{"value": "letterboxd", "label": "Letterboxd"},
					{"value": "tomatoes", "label": "Rotten Tomatoes (Critics)"},
					{"value": "audience", "label": "Rotten Tomatoes (Audience)"},
					{"value": "metacritic", "label": "Metacritic"},
				},
			},
		},
	},
	"liveTV": map[string]interface{}{
		"label":       "Live TV",
		"icon":        "tv",
		"order":       3,
		"inheritFrom": "live",
		"testable":    true,
		"fields": map[string]interface{}{
			"mode": map[string]interface{}{
				"type":        "select",
				"label":       "Source Type",
				"description": "How to source the IPTV playlist for this profile.",
				"order":       0,
				"options":     []map[string]string{{"value": "m3u", "label": "M3U Playlist URL"}, {"value": "hdhomerun", "label": "HDHomeRun"}, {"value": "xtream", "label": "Xtream Codes"}, {"value": "stremio", "label": "Stremio Addon"}, {"value": "stalker", "label": "Stalker Portal"}},
			},
			"hdhomerunHost":           map[string]interface{}{"type": "text", "label": "HDHomeRun Tuner Address", "description": "Tuner IP or hostname reachable from the backend (for example 192.168.1.100 or hdhomerun.local). Channels are loaded automatically from the tuner.", "placeholder": "192.168.1.100", "required": true, "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 5, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideEmail":     map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Email", "description": "Email associated with your HDHomeRun account. Required, together with the guide device IDs, to download the full guide. Without both, only the limited guide from automatic tuner authentication is available.", "placeholder": "you@example.com", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 6, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideDeviceIds": map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Device IDs", "description": "Comma-separated 8-character device IDs shown in the tuner web UI, for example 10AFFFFF,10BFFFFF. Required, together with the guide email, to download the full guide. The tuner address is still required for channels and playback.", "placeholder": "10AFFFFF,10BFFFFF", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 7, "group": "connection", "groupLabel": "Connection"},
			"playlistUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Playlist URL",
				"description": "M3U playlist URL",
				"order":       1,
				"showWhen":    map[string]interface{}{"field": "mode", "value": "m3u"},
			},
			"manifestUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Manifest URL",
				"description": "Stremio addon manifest URL (e.g. https://example.com/manifest.json). Channels are built from the addon's catalogs.",
				"placeholder": "https://example.com/manifest.json",
				"order":       1,
				"showWhen":    map[string]interface{}{"field": "mode", "value": "stremio"},
			},
			"proxyUrl": map[string]interface{}{
				"type":        "text",
				"label":       "Proxy URL",
				"description": "Optional proxy for this profile's Live TV requests (for example socks5://127.0.0.1:18080).",
				"placeholder": "socks5://127.0.0.1:18080",
				"order":       2,
			},
			"xtreamHost": map[string]interface{}{
				"type":        "text",
				"label":       "Server URL",
				"description": "Xtream Codes server URL (e.g., http://example.com:8080)",
				"placeholder": "http://example.com:8080",
				"order":       2,
				"showWhen":    map[string]interface{}{"field": "mode", "value": "xtream"},
			},
			"xtreamUsername": map[string]interface{}{
				"type":        "text",
				"label":       "Username",
				"description": "Xtream Codes username",
				"order":       3,
				"showWhen":    map[string]interface{}{"field": "mode", "value": "xtream"},
			},
			"xtreamPassword": map[string]interface{}{
				"type":        "password",
				"label":       "Password",
				"description": "Xtream Codes password",
				"order":       4,
				"showWhen":    map[string]interface{}{"field": "mode", "value": "xtream"},
			},
			"stalkerPortalUrl":    map[string]interface{}{"type": "text", "label": "Portal URL", "placeholder": "http://provider.example/stalker_portal/c/", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 2},
			"stalkerMac":          map[string]interface{}{"type": "password", "label": "MAC Address", "placeholder": "00:1A:79:00:00:00", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 3},
			"stalkerModel":        map[string]interface{}{"type": "text", "label": "MAG Model", "placeholder": "MAG254", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 4},
			"stalkerSerialNumber": map[string]interface{}{"type": "password", "label": "Serial Number", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 5},
			"stalkerDeviceId":     map[string]interface{}{"type": "password", "label": "Device ID", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 6},
			"stalkerDeviceId2":    map[string]interface{}{"type": "password", "label": "Device ID 2", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 7},
			"stalkerSignature":    map[string]interface{}{"type": "password", "label": "Signature", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 8},
			"maxStreams": map[string]interface{}{
				"type":        "number",
				"label":       "Max Streams",
				"description": "Maximum concurrent Live TV streams per provider (0 = unlimited)",
				"order":       5,
			},
			"streamFormat": map[string]interface{}{
				"type":        "select",
				"label":       "Stream Format",
				"description": "HLS re-segments the stream via FFmpeg (more compatible). Direct proxies the source stream (lower latency, less CPU).",
				"options":     []map[string]string{{"value": "hls", "label": "HLS"}, {"value": "direct", "label": "Direct (MPEG-TS)"}},
				"order":       6,
			},
			"playlistCacheTtlHours": map[string]interface{}{
				"type":        "number",
				"label":       "Cache TTL (hours)",
				"description": "Playlist cache duration",
				"order":       7,
			},
			"probeSizeMb": map[string]interface{}{
				"type":        "number",
				"label":       "Probe Size (MB)",
				"description": "FFmpeg probesize for stream analysis (0 = default ~5MB). Higher values improve stability but increase initial buffering.",
				"order":       8,
			},
			"analyzeDurationSec": map[string]interface{}{
				"type":        "number",
				"label":       "Analyze Duration (sec)",
				"description": "FFmpeg analyzeduration in seconds (0 = default ~5s). Higher values help with problematic streams.",
				"order":       9,
			},
			"lowLatency": map[string]interface{}{
				"type":        "boolean",
				"label":       "Low Latency Mode",
				"description": "Reduce buffering for lower latency (may cause instability with poor connections)",
				"order":       10,
			},
			"filtering.maxChannels": map[string]interface{}{
				"type":        "number",
				"label":       "Max Total Channels",
				"description": "Overall channel limit (0 = no limit)",
				"order":       12,
			},
			"epg.enabled": map[string]interface{}{
				"type":        "boolean",
				"label":       "Enable EPG",
				"description": "Enable Electronic Program Guide for live TV channels",
				"order":       13,
			},
			"epg.xmltvUrl": map[string]interface{}{
				"type":        "text",
				"label":       "XMLTV URL",
				"description": "URL to XMLTV EPG data (supports .xml and .xml.gz). For Xtream or HDHomeRun, leave empty to fetch the guide automatically. HDHomeRun provides 2 days free or 14 days with a DVR guide subscription, refreshed every 20-28 hours.",
				"placeholder": "http://example.com/epg.xml.gz",
				"showWhen":    map[string]interface{}{"field": "epg.enabled", "value": true},
				"order":       14,
			},
			"epg.refreshIntervalHours": map[string]interface{}{
				"type":        "number",
				"label":       "EPG Refresh Interval (hours)",
				"description": "How often to refresh EPG data (default: 12)",
				"showWhen":    map[string]interface{}{"field": "epg.enabled", "value": true},
				"order":       15,
			},
			"epg.retentionDays": map[string]interface{}{
				"type":        "number",
				"label":       "EPG Retention (days)",
				"description": "How many days of EPG data to keep (default: 7)",
				"showWhen":    map[string]interface{}{"field": "epg.enabled", "value": true},
				"order":       16,
			},
			"epg.timeOffsetMinutes": map[string]interface{}{
				"type":        "number",
				"label":       "EPG Time Offset (minutes)",
				"description": "Shift EPG program times by this many minutes. Use positive values to move programs forward, negative to move them backward.",
				"showWhen":    map[string]interface{}{"field": "epg.enabled", "value": true},
				"order":       17,
			},
		},
	},
	"liveTV.sources": map[string]interface{}{
		"label":       "Live TV",
		"icon":        "tv",
		"group":       "providers",
		"order":       3,
		"inheritFrom": "live.sources",
		"is_array":    true,
		"parent":      "liveTV",
		"key":         "sources",
		"fields": map[string]interface{}{
			"id":                       map[string]interface{}{"type": "text", "label": "ID", "description": "Stable source identifier. Leave blank to auto-generate.", "order": 0},
			"name":                     map[string]interface{}{"type": "text", "label": "Name", "description": "Display name shown in the apps.", "order": 1},
			"mode":                     map[string]interface{}{"type": "select", "label": "Source Type", "options": []map[string]string{{"value": "m3u", "label": "M3U Playlist URL"}, {"value": "hdhomerun", "label": "HDHomeRun"}, {"value": "xtream", "label": "Xtream Codes"}, {"value": "stremio", "label": "Stremio Addon"}, {"value": "stalker", "label": "Stalker Portal"}}, "description": "How to source this IPTV provider.", "order": 2},
			"hdhomerunHost":            map[string]interface{}{"type": "text", "label": "HDHomeRun Tuner Address", "description": "Tuner IP or hostname reachable from the backend (for example 192.168.1.100 or hdhomerun.local). Channels are loaded automatically from the tuner.", "placeholder": "192.168.1.100", "required": true, "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 5, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideEmail":      map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Email", "description": "Email associated with your HDHomeRun account. Required, together with the guide device IDs, to download the full guide. Without both, only the limited guide from automatic tuner authentication is available.", "placeholder": "you@example.com", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 6, "group": "connection", "groupLabel": "Connection"},
			"hdhomerunGuideDeviceIds":  map[string]interface{}{"type": "text", "label": "HDHomeRun Guide Device IDs", "description": "Comma-separated 8-character device IDs shown in the tuner web UI, for example 10AFFFFF,10BFFFFF. Required, together with the guide email, to download the full guide. The tuner address is still required for channels and playback.", "placeholder": "10AFFFFF,10BFFFFF", "showWhen": map[string]interface{}{"field": "mode", "value": "hdhomerun"}, "order": 7, "group": "connection", "groupLabel": "Connection"},
			"playlistUrl":              map[string]interface{}{"type": "text", "label": "Playlist URL", "description": "M3U playlist URL.", "showWhen": map[string]interface{}{"field": "mode", "value": "m3u"}, "order": 3},
			"manifestUrl":              map[string]interface{}{"type": "text", "label": "Manifest URL", "description": "Stremio addon manifest URL (e.g. https://example.com/manifest.json). Channels are built from the addon's catalogs.", "placeholder": "https://example.com/manifest.json", "showWhen": map[string]interface{}{"field": "mode", "value": "stremio"}, "order": 3},
			"proxyUrl":                 map[string]interface{}{"type": "text", "label": "Proxy URL", "description": "Optional proxy for this Live TV source (for example socks5://127.0.0.1:18080).", "placeholder": "socks5://127.0.0.1:18080", "order": 4},
			"xtreamHost":               map[string]interface{}{"type": "text", "label": "Server URL", "description": "Xtream Codes server URL (e.g., http://example.com:8080)", "placeholder": "http://example.com:8080", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 4},
			"xtreamUsername":           map[string]interface{}{"type": "text", "label": "Username", "description": "Xtream Codes username", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 5},
			"xtreamPassword":           map[string]interface{}{"type": "password", "label": "Password", "description": "Xtream Codes password", "showWhen": map[string]interface{}{"field": "mode", "value": "xtream"}, "order": 6},
			"stalkerPortalUrl":         map[string]interface{}{"type": "text", "label": "Portal URL", "placeholder": "http://provider.example/stalker_portal/c/", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 4},
			"stalkerMac":               map[string]interface{}{"type": "password", "label": "MAC Address", "placeholder": "00:1A:79:00:00:00", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 5},
			"stalkerModel":             map[string]interface{}{"type": "text", "label": "MAG Model", "placeholder": "MAG254", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 6},
			"stalkerSerialNumber":      map[string]interface{}{"type": "password", "label": "Serial Number", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 7},
			"stalkerDeviceId":          map[string]interface{}{"type": "password", "label": "Device ID", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 8},
			"stalkerDeviceId2":         map[string]interface{}{"type": "password", "label": "Device ID 2", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 9},
			"stalkerSignature":         map[string]interface{}{"type": "password", "label": "Signature", "showWhen": map[string]interface{}{"field": "mode", "value": "stalker"}, "order": 10},
			"maxStreams":               map[string]interface{}{"type": "number", "label": "Max Streams", "description": "Maximum concurrent Live TV streams for this source (0 = unlimited)", "order": 7},
			"streamFormat":             map[string]interface{}{"type": "select", "label": "Stream Format", "description": "HLS re-segments the stream via FFmpeg (more compatible). Direct proxies the source stream (lower latency, less CPU).", "options": []map[string]string{{"value": "hls", "label": "HLS"}, {"value": "direct", "label": "Direct (MPEG-TS)"}}, "order": 8},
			"playlistCacheTtlHours":    map[string]interface{}{"type": "number", "label": "Cache TTL (hours)", "description": "Playlist cache duration", "order": 9},
			"probeSizeMb":              map[string]interface{}{"type": "number", "label": "Probe Size (MB)", "description": "FFmpeg probesize for stream analysis (0 = default ~5MB). Higher values improve stability but increase initial buffering.", "order": 10},
			"analyzeDurationSec":       map[string]interface{}{"type": "number", "label": "Analyze Duration (sec)", "description": "FFmpeg analyzeduration in seconds (0 = default ~5s). Higher values help with problematic streams.", "order": 11},
			"lowLatency":               map[string]interface{}{"type": "boolean", "label": "Low Latency Mode", "description": "Reduce buffering for lower latency (may cause instability with poor connections)", "order": 12},
			"filtering.maxChannels":    map[string]interface{}{"type": "number", "label": "Max Total Channels", "description": "Overall channel limit for this source (0 = no limit)", "order": 14},
			"epg.enabled":              map[string]interface{}{"type": "boolean", "label": "Enable EPG", "description": "Enable Electronic Program Guide for this source", "order": 15},
			"epg.xmltvUrl":             map[string]interface{}{"type": "text", "label": "XMLTV URL", "description": "URL to XMLTV EPG data (supports .xml and .xml.gz). For Xtream or HDHomeRun, leave empty to fetch the guide automatically. HDHomeRun provides 2 days free or 14 days with a DVR guide subscription, refreshed every 20-28 hours.", "placeholder": "http://example.com/epg.xml.gz", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 16},
			"epg.refreshIntervalHours": map[string]interface{}{"type": "number", "label": "EPG Refresh Interval (hours)", "description": "How often to refresh EPG data (default: 12)", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 17},
			"epg.retentionDays":        map[string]interface{}{"type": "number", "label": "EPG Retention (days)", "description": "How many days of EPG data to keep (default: 7)", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 18},
			"epg.timeOffsetMinutes":    map[string]interface{}{"type": "number", "label": "EPG Time Offset (minutes)", "description": "Shift EPG program times by this many minutes. Use positive values to move programs forward, negative to move them backward.", "showWhen": map[string]interface{}{"field": "epg.enabled", "value": true}, "order": 19},
			"enabled":                  map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Include this source in Live TV.", "order": 20},
		},
	},
}

// AdminUIHandler serves the admin dashboard UI
type AdminUIHandler struct {
	GuideChanged          func()
	usenetSpeed           usenetSpeedSampler
	settingsTemplate      *template.Template
	sportsTemplate        *template.Template
	presetsTemplate       *template.Template
	sportsHandler         *SportsHandler
	statusTemplate        *template.Template
	historyTemplate       *template.Template
	toolsTemplate         *template.Template
	hiddenItemsTemplate   *template.Template
	resolvedNZBTemplate   *template.Template
	badStreamsTemplate    *template.Template
	shareLinksTemplate    *template.Template
	searchTemplate        *template.Template
	playbackTemplate      *template.Template
	loginTemplate         *template.Template
	registerTemplate      *template.Template
	accountsTemplate      *template.Template
	pairedDevicesTemplate *template.Template
	jfDevicesTemplate     *template.Template
	libraryTemplate       *template.Template
	kidsSettingsTemplate  *template.Template
	backupTemplate        *template.Template
	calendarTemplate      *template.Template
	performanceTemplate   *template.Template
	logsTemplate          *template.Template
	connectionsTemplate   *template.Template
	prequeueTemplate      *template.Template
	recordingsTemplate    *template.Template
	liveLineupTemplate    *template.Template
	onboardingTemplate    *template.Template
	notificationsTemplate *template.Template
	settingsPath          string
	logFile               string
	hlsManager            *HLSManager
	usersService          *users.Service
	userSettingsService   *user_settings.Service
	usenetPoolManager     internalpool.Manager
	historyService        *history.Service
	watchlistService      *watchlist.Service
	hiddenItemsService    hiddenItemsService
	accountsService       *accounts.Service
	parentAuthorization   *parentauth.Guard
	invitationsService    *invitations.Service
	remoteAccessService   *remoteaccess.Service
	sessionsService       *sessions.Service
	plexClient            *plex.Client
	traktClient           *trakt.Client
	configManager         *config.Manager
	metadataService       MetadataService
	debridSearchService   *debrid.SearchService
	localMediaService     *localmedia.Service
	remoteMediaService    *remotemedia.Service
	libraryAccessService  *libraryaccess.Service
	calendarService       *calendar.Service
	clientsService        clientsService
	clientSettingsService clientSettingsService
	logsHandler           *LogsHandler
	resolvedNZBService    resolvedNZBService
	notificationService   *notifications.Service
	databaseMaintenance   databaseMaintenanceService
	serverBasePath        string // server-level base path from config (e.g. "/mediastorm")
}

type databaseMaintenanceService interface {
	ClearWatchHistory() (int, error)
	ClearPlaybackProgress() (int, error)
	ClearWatchlists() (int, error)
}

type adminDatabaseMaintenance struct {
	history   *history.Service
	watchlist *watchlist.Service
}

func (m adminDatabaseMaintenance) ClearWatchHistory() (int, error) {
	return m.history.ClearWatchHistory()
}

func (m adminDatabaseMaintenance) ClearPlaybackProgress() (int, error) {
	return m.history.ClearPlaybackProgress()
}

func (m adminDatabaseMaintenance) ClearWatchlists() (int, error) {
	return m.watchlist.Clear()
}

type resolvedNZBService interface {
	ListResolvedNZBs(ctx context.Context, filter string, page, perPage int) (*importer.ResolvedNZBListResult, error)
	DeleteResolvedNZB(ctx context.Context, key string) error
}

// MetadataService interface for metadata operations
type MetadataService interface {
	ClearCache() error
	MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
	SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	SeriesInfo(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error)
	GetCacheManagerStatus() metadata.CacheManagerStatus
	RefreshTrendingCache()
	GetTopTenWorkerStatus() metadata.TopTenWorkerStatus
	TriggerTopTenRefresh()
}

// SetMetadataService sets the metadata service for cache clearing and overview fetching
func (h *AdminUIHandler) SetMetadataService(ms MetadataService) {
	h.metadataService = ms
}

// SetDebridSearchService sets the debrid search service for scraper hot reloads.
func (h *AdminUIHandler) SetDebridSearchService(ds *debrid.SearchService) {
	h.debridSearchService = ds
}

// SetUsenetPoolManager sets the live NNTP pool used for dashboard diagnostics.
func (h *AdminUIHandler) SetUsenetPoolManager(pm internalpool.Manager) {
	h.usenetPoolManager = pm
}

// SetHistoryService sets the history service for watch history data
func (h *AdminUIHandler) SetHistoryService(hs *history.Service) {
	h.historyService = hs
}

// SetWatchlistService sets the watchlist service for importing items
func (h *AdminUIHandler) SetWatchlistService(ws *watchlist.Service) {
	h.watchlistService = ws
}

// SetDatabaseMaintenanceServices enables master-only destructive database
// maintenance actions while keeping service caches consistent.
func (h *AdminUIHandler) SetDatabaseMaintenanceServices(hs *history.Service, ws *watchlist.Service) {
	h.databaseMaintenance = adminDatabaseMaintenance{history: hs, watchlist: ws}
}

func (h *AdminUIHandler) SetHiddenItemsService(svc hiddenItemsService) {
	h.hiddenItemsService = svc
}

// SetLocalMediaService sets the local media service for library management.
func (h *AdminUIHandler) SetLocalMediaService(ls *localmedia.Service) {
	h.localMediaService = ls
}

func (h *AdminUIHandler) SetRemoteMediaService(service *remotemedia.Service) {
	h.remoteMediaService = service
}

func (h *AdminUIHandler) SetLibraryAccessService(service *libraryaccess.Service) {
	h.libraryAccessService = service
}

// SetAccountsService sets the accounts service for account management
func (h *AdminUIHandler) SetAccountsService(as *accounts.Service) {
	h.accountsService = as
	if as != nil {
		h.parentAuthorization = parentauth.New(as)
	} else {
		h.parentAuthorization = nil
	}
}

// SetInvitationsService sets the invitations service for invitation link management
func (h *AdminUIHandler) SetInvitationsService(is *invitations.Service) {
	h.invitationsService = is
}

// SetRemoteAccessService sets the service used for paired app connection invites.
func (h *AdminUIHandler) SetRemoteAccessService(rs *remoteaccess.Service) {
	h.remoteAccessService = rs
}

// SetSessionsService sets the sessions service for session management
func (h *AdminUIHandler) SetSessionsService(ss *sessions.Service) {
	h.sessionsService = ss
}

// SetClientsService sets the clients service for propagation
func (h *AdminUIHandler) SetClientsService(cs clientsService) {
	h.clientsService = cs
}

// SetClientSettingsService sets the client settings service for propagation
func (h *AdminUIHandler) SetClientSettingsService(css clientSettingsService) {
	h.clientSettingsService = css
}

func (h *AdminUIHandler) SetLogsHandler(lh *LogsHandler) {
	h.logsHandler = lh
}

func (h *AdminUIHandler) SetResolvedNZBService(svc resolvedNZBService) {
	h.resolvedNZBService = svc
}

// SetCalendarService sets the calendar service for the calendar admin page
func (h *AdminUIHandler) SetCalendarService(cs *calendar.Service) {
	h.calendarService = cs
}

func (h *AdminUIHandler) SetNotificationService(service *notifications.Service) {
	h.notificationService = service
}

// NewAdminUIHandler creates a new admin UI handler
func NewAdminUIHandler(settingsPath, logFile string, hlsManager *HLSManager, usersService *users.Service, userSettingsService *user_settings.Service, configManager *config.Manager) *AdminUIHandler {
	funcMap := template.FuncMap{
		"staticAssetVersion": staticAssetVersion,
		"buildDigest":        GetBackendCommit,
		"json": func(v interface{}) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		"hasSuffix": func(s, suffix string) bool {
			return strings.HasSuffix(s, suffix)
		},
		// onPage reports whether the current path ends with any of the given
		// page suffixes; the sidebar uses it for link and group active state.
		"onPage": func(currentPath string, suffixes ...string) bool {
			for _, suffix := range suffixes {
				if strings.HasSuffix(currentPath, suffix) {
					return true
				}
			}
			return false
		},
		"countEnabled": func(items []interface{}) int {
			count := 0
			for _, item := range items {
				if m, ok := item.(map[string]interface{}); ok {
					if enabled, ok := m["enabled"].(bool); ok && enabled {
						count++
					}
				}
			}
			return count
		},
		"countEnabledProviders": func(providers []config.UsenetSettings) int {
			count := 0
			for _, p := range providers {
				if p.Enabled {
					count++
				}
			}
			return count
		},
		"countEnabledIndexers": func(indexers []config.IndexerConfig) int {
			count := 0
			for _, i := range indexers {
				if i.Enabled {
					count++
				}
			}
			return count
		},
		"countEnabledScrapers": func(scrapers []config.TorrentScraperConfig) int {
			count := 0
			for _, s := range scrapers {
				if s.Enabled {
					count++
				}
			}
			return count
		},
		"countEnabledDebrid": func(providers []config.DebridProviderSettings) int {
			count := 0
			for _, p := range providers {
				if p.Enabled {
					count++
				}
			}
			return count
		},
		"hasEnabledUsenetEngine": func(engines []config.UsenetEngineSettings) bool {
			for _, e := range engines {
				if e.Enabled {
					return true
				}
			}
			return false
		},
		"totalConnections": func(providers []config.UsenetSettings) int {
			total := 0
			for _, p := range providers {
				if p.Enabled {
					total += p.Connections
				}
			}
			return total
		},
		"hasFiltering": func(f config.FilterSettings) bool {
			return f.HDRDVPolicy != "" && f.HDRDVPolicy != config.HDRDVPolicyNoExclusion || f.MaxSizeMovieGB > 0 || len(f.FilterOutTerms) > 0
		},
		"liveTVConfigurationLabel": liveTVConfigurationLabel,
		"join":                     strings.Join,
		// brandingURL resolves an admin webui branding surface to a custom
		// uploaded image (reusing the app branding slots) when one is present,
		// otherwise falls back to the bundled static asset. The server base
		// path is derived from current settings so it stays correct at runtime.
		"staticURL":   func(file string) string { return staticURLFor(configManager, file) },
		"manifestURL": func() string { return adminManifestURLFor(configManager) },
		"brandingURL": func(slotName, defaultStatic string) string {
			settings, err := configManager.Load()
			if err != nil {
				return staticBrandingURL("", defaultStatic)
			}
			base := ""
			if settings.Server.BasePath != "" {
				base = "/" + strings.Trim(settings.Server.BasePath, "/")
				if base == "/" {
					base = ""
				}
			}
			return webUIBrandingURL(settings, base, slotName, defaultStatic)
		},
	}

	// Read base template
	baseContent, err := adminTemplates.ReadFile("admin_templates/base.html")
	if err != nil {
		fmt.Printf("Error reading base template: %v\n", err)
	}

	// Helper to create a page template with base
	createPageTemplate := func(pageName string) *template.Template {
		pageContent, err := adminTemplates.ReadFile("admin_templates/" + pageName)
		if err != nil {
			fmt.Printf("Error reading %s: %v\n", pageName, err)
			return nil
		}
		tmpl := template.New("page").Funcs(funcMap)
		tmpl, err = tmpl.Parse(string(baseContent))
		if err != nil {
			fmt.Printf("Error parsing base for %s: %v\n", pageName, err)
			return nil
		}
		tmpl, err = tmpl.Parse(string(pageContent))
		if err != nil {
			fmt.Printf("Error parsing %s: %v\n", pageName, err)
			return nil
		}
		return tmpl
	}

	// Create login template (standalone, no base)
	var loginTmpl *template.Template
	loginContent, err := adminTemplates.ReadFile("admin_templates/login.html")
	if err != nil {
		fmt.Printf("Error reading login.html: %v\n", err)
	} else {
		loginTmpl, err = template.New("login").Funcs(funcMap).Parse(string(loginContent))
		if err != nil {
			fmt.Printf("Error parsing login.html: %v\n", err)
		}
	}

	// Create register template (standalone, no base)
	var registerTmpl *template.Template
	registerContent, err := adminTemplates.ReadFile("admin_templates/register.html")
	if err != nil {
		fmt.Printf("Error reading register.html: %v\n", err)
	} else {
		registerTmpl, err = template.New("register").Funcs(funcMap).Parse(string(registerContent))
		if err != nil {
			fmt.Printf("Error parsing register.html: %v\n", err)
		}
	}

	// Load server base path from config
	var serverBasePath string
	if configManager != nil {
		if settings, err := configManager.Load(); err == nil {
			serverBasePath = "/" + strings.Trim(settings.Server.BasePath, "/")
			if serverBasePath == "/" {
				serverBasePath = ""
			}
		}
	}

	return &AdminUIHandler{
		settingsTemplate:      createPageTemplate("settings.html"),
		sportsTemplate:        createPageTemplate("sports.html"),
		presetsTemplate:       createPageTemplate("quality_presets.html"),
		statusTemplate:        createPageTemplate("status.html"),
		historyTemplate:       createPageTemplate("history.html"),
		toolsTemplate:         createPageTemplate("tools.html"),
		hiddenItemsTemplate:   createPageTemplate("hidden_items.html"),
		resolvedNZBTemplate:   createPageTemplate("resolved_nzbs.html"),
		badStreamsTemplate:    createPageTemplate("bad_streams.html"),
		shareLinksTemplate:    createPageTemplate("share_links.html"),
		searchTemplate:        createPageTemplate("search.html"),
		playbackTemplate:      createPageTemplate("playback.html"),
		loginTemplate:         loginTmpl,
		registerTemplate:      registerTmpl,
		accountsTemplate:      createPageTemplate("accounts.html"),
		pairedDevicesTemplate: createPageTemplate("paired_devices.html"),
		jfDevicesTemplate:     createPageTemplate("jellyfin_devices.html"),
		libraryTemplate:       createPageTemplate("library.html"),
		kidsSettingsTemplate:  createPageTemplate("kids_settings.html"),
		backupTemplate:        createPageTemplate("backup.html"),
		calendarTemplate:      createPageTemplate("calendar.html"),
		performanceTemplate:   createPageTemplate("performance.html"),
		logsTemplate:          createPageTemplate("logs.html"),
		connectionsTemplate:   createPageTemplate("connections.html"),
		prequeueTemplate:      createPageTemplate("prequeue.html"),
		recordingsTemplate:    createPageTemplate("recordings.html"),
		liveLineupTemplate:    createPageTemplate("live_lineup.html"),
		onboardingTemplate:    createPageTemplate("onboarding.html"),
		notificationsTemplate: createPageTemplate("notifications.html"),
		settingsPath:          settingsPath,
		logFile:               logFile,
		hlsManager:            hlsManager,
		usersService:          usersService,
		userSettingsService:   userSettingsService,
		configManager:         configManager,
		plexClient:            plex.NewClient(plex.GenerateClientID()),
		traktClient:           trakt.NewClient("", ""), // Will be updated with credentials from settings
		serverBasePath:        serverBasePath,
	}
}

// liveTVConfigurationLabel describes the effective server-wide Live TV setup.
// Resolve the same named-source and legacy fields as playback so the dashboard
// cannot report "Not Set" for a configuration that Live TV is actively using.
func liveTVConfigurationLabel(settings config.LiveSettings) string {
	resolved := resolvedLiveSources(models.ResolvedLiveSource{
		Mode:                settings.Mode,
		PlaylistURL:         settings.PlaylistURL,
		ManifestURL:         settings.ManifestURL,
		ProxyURL:            settings.ProxyURL,
		XtreamHost:          settings.XtreamHost,
		XtreamUsername:      settings.XtreamUsername,
		XtreamPassword:      settings.XtreamPassword,
		StalkerPortalURL:    settings.StalkerPortalURL,
		StalkerMAC:          settings.StalkerMAC,
		StalkerSerialNumber: settings.StalkerSerialNumber,
		StalkerDeviceID:     settings.StalkerDeviceID,
		StalkerDeviceID2:    settings.StalkerDeviceID2,
		StalkerSignature:    settings.StalkerSignature,
		StalkerModel:        settings.StalkerModel,
		PlaylistSources:     configPlaylistSourcesToModel(settings.PlaylistSources),
		Sources:             configPlaylistSourcesToModel(settings.Sources),
	})
	if len(resolved) == 0 {
		return ""
	}

	mode := resolved[0].Mode
	for _, source := range resolved[1:] {
		if source.Mode != mode {
			return "Live TV Configured"
		}
	}

	switch mode {
	case "xtream":
		return "Xtream Configured"
	case "stremio":
		return "Stremio Configured"
	case "stalker":
		return "Stalker Configured"
	default:
		return "M3U Configured"
	}
}

func (h *AdminUIHandler) GetHardwareAccelerationStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.hlsManager == nil {
		_ = json.NewEncoder(w).Encode(HWAccelStatus{
			Configured:       "auto",
			EffectiveEncoder: "unavailable",
		})
		return
	}
	_ = json.NewEncoder(w).Encode(h.hlsManager.HardwareAccelerationStatus())
}

// AdminPageData holds data for admin page templates
type AdminPageData struct {
	CurrentPath    string
	BasePath       string // e.g. "/mediastorm/admin" or "/admin"
	ServerBasePath string // server-level prefix only, e.g. "/mediastorm" or ""
	IsAdmin        bool   // true for master accounts, false for regular accounts
	AccountID      string // Account ID for scoping data (empty for master)
	Username       string // Username of logged in account
	Settings       config.Settings
	Schema         map[string]interface{}
	Groups         []map[string]string
	SettingsLayout []SettingsLayoutCategory
	Status         AdminStatus
	Users          []models.User
	UserOverrides  map[string]bool // Map of userID -> hasOverrides for showing indicators
	Version        string
	BuildID        string
	NoProfiles     bool // true when non-admin user has no profiles
	Presets        []config.Preset
	HiddenItems    []adminHiddenItem
	// DashboardLayout is the saved dashboard layout as JSON, embedded in the
	// status page so the module grid renders without a follow-up fetch.
	DashboardLayout template.JS
}

// AdminStatus holds backend status information
type AdminStatus struct {
	BackendReachable bool      `json:"backend_reachable"`
	Timestamp        time.Time `json:"timestamp"`
	StartedAt        time.Time `json:"started_at"`
	UptimeSeconds    float64   `json:"uptime_seconds"`
	UsenetTotal      int       `json:"usenet_total"`
	DebridStatus     string    `json:"debrid_status"`
}

// SettingsPage serves the settings management page
func (h *AdminUIHandler) SettingsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	if !isAdmin {
		// Non-master accounts only see their own live sources and never any
		// credentials: the page embeds these settings into its HTML.
		settings = config.FilterLiveSettingsForAccount(settings, accountID)
		redactSettings(&settings)
	}

	usersList := h.getScopedUsers(isAdmin, accountID)

	// Check if non-admin user has no profiles
	noProfiles := !isAdmin && len(usersList) == 0

	// Get user override information for dropdown indicators
	var userOverrides map[string]bool
	if h.userSettingsService != nil {
		userOverrides = h.userSettingsService.GetUsersWithOverrides()
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/settings",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Schema:         SettingsSchema,
		Groups:         SettingsGroups,
		SettingsLayout: SettingsLayout,
		Users:          usersList,
		UserOverrides:  userOverrides,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     noProfiles,
		Presets:        config.LoadPresets(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.settingsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Settings template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// StatusPage serves the server status page
func (h *AdminUIHandler) StatusPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	status := h.getStatus(settings)

	data := AdminPageData{
		CurrentPath:    basePath + "/status",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Schema:         SettingsSchema,
		Status:         status,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}
	if path, err := h.dashboardLayoutPath(); err == nil {
		if layout, err := loadAdminDashboardLayout(path); err == nil {
			if encoded, err := json.Marshal(dashboardLayoutResponse(layout)); err == nil {
				data.DashboardLayout = template.JS(encoded)
			}
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.statusTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Status template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// OnboardingPage serves the guided first-run setup wizard.
func (h *AdminUIHandler) OnboardingPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/onboarding",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.onboardingTemplate == nil {
		http.Error(w, "Onboarding template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.onboardingTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Onboarding template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

type onboardingStatus struct {
	Completed                 bool `json:"completed"`
	Skipped                   bool `json:"skipped"`
	NeedsOnboarding           bool `json:"needsOnboarding"`
	SetupComplete             bool `json:"setupComplete"`
	AdminWalkthroughDismissed bool `json:"adminWalkthroughDismissed"`
	DefaultPassword           bool `json:"defaultPassword"`
	HasStreamingProvider      bool `json:"hasStreamingProvider"`
	HasSearchSource           bool `json:"hasSearchSource"`
	HasMetadataProvider       bool `json:"hasMetadataProvider"`
	HasUsableProfile          bool `json:"hasUsableProfile"`
	AccountCount              int  `json:"accountCount"`
	ProfileCount              int  `json:"profileCount"`
	EnabledDebridProviders    int  `json:"enabledDebridProviders"`
	EnabledUsenetProviders    int  `json:"enabledUsenetProviders"`
	EnabledTorrentScrapers    int  `json:"enabledTorrentScrapers"`
	EnabledUsenetIndexers     int  `json:"enabledUsenetIndexers"`
}

func (h *AdminUIHandler) buildOnboardingStatus() (onboardingStatus, error) {
	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		return onboardingStatus{}, err
	}

	status := onboardingStatus{
		Completed:                 settings.UI.OnboardingCompleted,
		Skipped:                   settings.UI.OnboardingSkipped,
		AdminWalkthroughDismissed: settings.UI.AdminWalkthroughDismissed,
	}

	if h.accountsService != nil {
		status.DefaultPassword = h.accountsService.HasDefaultPassword()
		status.AccountCount = len(h.accountsService.List())
	}
	if h.usersService != nil {
		status.ProfileCount = len(h.usersService.List())
	}

	for _, p := range settings.Streaming.DebridProviders {
		if p.Enabled {
			status.EnabledDebridProviders++
		}
	}
	for _, p := range settings.Usenet {
		if p.Enabled {
			status.EnabledUsenetProviders++
		}
	}
	for _, s := range settings.TorrentScrapers {
		if s.Enabled {
			status.EnabledTorrentScrapers++
		}
	}
	for _, i := range settings.Indexers {
		if i.Enabled {
			status.EnabledUsenetIndexers++
		}
	}

	// Hybrid needs either the usenet or the debrid path, not both; external
	// usenet engines count as streaming providers; TMDB or TVDB covers search.
	paths := diagnostics.PathsFor(settings, "")
	status.HasStreamingProvider = paths.Streamable()
	status.HasSearchSource = paths.UsableSearch()
	status.HasMetadataProvider = diagnostics.HasMetadata(settings)
	status.HasUsableProfile = status.ProfileCount > 0
	status.SetupComplete = !status.DefaultPassword && status.HasStreamingProvider && status.HasSearchSource && status.HasMetadataProvider && status.HasUsableProfile
	status.NeedsOnboarding = !status.Completed && !status.Skipped && !status.SetupComplete

	return status, nil
}

// GetOnboardingStatus returns first-run setup progress for the admin wizard.
func (h *AdminUIHandler) GetOnboardingStatus(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	status, err := h.buildOnboardingStatus()
	if err != nil {
		http.Error(w, "Failed to load onboarding status", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

func (h *AdminUIHandler) updateOnboardingState(update func(*config.Settings)) error {
	// Use the shared manager when it owns this file so the write is
	// serialised with every other settings writer.
	mgr := h.configManager
	if mgr == nil || mgr.ConfigPath() != h.settingsPath {
		mgr = config.NewManager(h.settingsPath)
	}
	return mgr.Update(func(settings *config.Settings) error {
		update(settings)
		return nil
	})
}

// DismissAdminWalkthrough marks the post-onboarding admin tour as shown for this instance.
func (h *AdminUIHandler) DismissAdminWalkthrough(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if err := h.updateOnboardingState(func(settings *config.Settings) {
		settings.UI.AdminWalkthroughDismissed = true
		settings.UI.AdminWalkthroughDismissedAt = now
	}); err != nil {
		http.Error(w, "Failed to save walkthrough state", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "dismissed"})
}

// SkipOnboarding marks first-run setup as skipped.
func (h *AdminUIHandler) SkipOnboarding(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if err := h.updateOnboardingState(func(settings *config.Settings) {
		settings.UI.OnboardingSkipped = true
		settings.UI.OnboardingSkippedAt = now
	}); err != nil {
		http.Error(w, "Failed to save onboarding state", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "skipped"})
}

// CompleteOnboarding marks first-run setup as complete.
func (h *AdminUIHandler) CompleteOnboarding(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if err := h.updateOnboardingState(func(settings *config.Settings) {
		settings.UI.OnboardingCompleted = true
		settings.UI.OnboardingCompletedAt = now
	}); err != nil {
		http.Error(w, "Failed to save onboarding state", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "completed"})
}

// HistoryPage serves the watch history page
func (h *AdminUIHandler) HistoryPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	// Check if non-admin user has no profiles
	noProfiles := !isAdmin && len(usersList) == 0

	data := AdminPageData{
		CurrentPath:    basePath + "/history",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     noProfiles,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.historyTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("History template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// GetSchema returns the settings schema as JSON
func (h *AdminUIHandler) GetSchema(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(SettingsSchema)
}

// GetStatus returns the backend status as JSON
func (h *AdminUIHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	status := h.getStatus(settings)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

// buildStreamsPayload builds the streams JSON payload for both the REST and SSE endpoints.
func addDashboardDeviceInfo(stream map[string]interface{}, clientID string, clientsByID map[string]models.Client) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return
	}
	stream["client_id"] = clientID
	client, ok := clientsByID[clientID]
	if !ok {
		return
	}
	nickname := strings.TrimSpace(client.Nickname)
	if nickname != "" {
		stream["device_nickname"] = nickname
	}
	displayName := nickname
	if displayName == "" {
		displayName = strings.TrimSpace(client.Name)
	}
	if displayName == "" {
		displayName = strings.TrimSpace(client.DeviceName)
	}
	if displayName == "" {
		displayName = strings.TrimSpace(client.DeviceType)
	}
	stream["device_name"] = displayName
	stream["device_type"] = strings.TrimSpace(client.DeviceType)
	stream["device_os"] = strings.TrimSpace(client.OS)
}

func (h *AdminUIHandler) buildStreamsPayload(isAdmin bool, accountID string) ([]byte, error) {
	// Pause detection thresholds
	const heartbeatEndedThreshold = 25 * time.Second
	const transportPauseThreshold = 30 * time.Second
	const transportHideThreshold = 60 * time.Second
	now := time.Now()
	clientsByID := make(map[string]models.Client)
	if h.clientsService != nil {
		for _, client := range h.clientsService.List() {
			clientsByID[client.ID] = client
		}
	}

	// Get allowed profile IDs for this account (for filtering)
	scopedUsers := h.getScopedUsers(isAdmin, accountID)
	allowedProfileIDs := make(map[string]bool)
	if !isAdmin {
		for _, u := range scopedUsers {
			allowedProfileIDs[u.ID] = true
		}
	}

	// Get all playback progress for matching
	var allProgress map[string][]models.PlaybackProgress
	if h.historyService != nil {
		allProgress = h.historyService.ListAllPlaybackProgress()
	}

	// Build user name -> ID map for reverse lookup
	nameToUserID := make(map[string]string)
	userIDToName := make(map[string]string)
	if h.usersService != nil {
		for _, user := range h.usersService.ListAll() {
			nameToUserID[strings.ToLower(user.Name)] = user.ID
			userIDToName[user.ID] = user.Name
		}
	}

	streams := []map[string]interface{}{}

	// Get HLS sessions
	if h.hlsManager != nil {
		h.hlsManager.mu.RLock()
		for _, session := range h.hlsManager.sessions {
			session.mu.RLock()
			// Skip "default" user streams - but only if profileName is also empty/default
			// (A stream with profileID="default" but valid profileName should still be shown)
			isDefaultProfile := strings.ToLower(session.ProfileID) == "default" || session.ProfileID == ""
			hasValidProfileName := session.ProfileName != "" && strings.ToLower(session.ProfileName) != "default"
			if isDefaultProfile && !hasValidProfileName {
				session.mu.RUnlock()
				continue
			}
			// Skip streams with 0 bytes transferred (not actually playing)
			if session.BytesStreamed == 0 {
				session.mu.RUnlock()
				continue
			}
			// Pause detection for HLS: use LastSegmentRequest (updated by keepalives)
			hlsActivity := session.LastSegmentRequest
			if hlsActivity.IsZero() {
				hlsActivity = session.LastAccess
			}
			// Skip streams that don't belong to this account's profiles
			if !isAdmin && !allowedProfileIDs[session.ProfileID] {
				session.mu.RUnlock()
				continue
			}
			filename := filepath.Base(session.Path)
			if filename == "" || filename == "." {
				filename = filepath.Base(session.OriginalPath)
			}

			// Match playback progress for position and media identification
			var matchedProgress *models.PlaybackProgress
			if !session.ViaShareLink {
				matchedProgress = findProgressByMediaMetadata(allProgress, session.ProfileID, session.ProfileName, session.MediaMetadata, nameToUserID)
			}
			duration := session.Duration
			var position, percent float64
			mediaType := session.MediaMetadata.MediaType
			title := session.MediaMetadata.Title
			if mediaType == "episode" && session.MediaMetadata.SeriesName != "" {
				title = session.MediaMetadata.SeriesName
			}
			episodeName := session.MediaMetadata.EpisodeName
			seasonNumber := session.MediaMetadata.SeasonNumber
			episodeNumber := session.MediaMetadata.EpisodeNumber
			year := session.MediaMetadata.Year
			posterURL := session.MediaMetadata.PosterURL
			externalIDs := streamExternalIDs(session.MediaMetadata.ItemID, session.MediaMetadata.ExternalIDs)

			if matchedProgress != nil {
				position = matchedProgress.Position
				percent = matchedProgress.PercentWatched
				if matchedProgress.Duration > 0 {
					duration = matchedProgress.Duration
				}
				// Media identification
				mediaType = matchedProgress.MediaType
				externalIDs = streamExternalIDs(matchedProgress.ItemID, matchedProgress.ExternalIDs)
				if matchedProgress.MediaType == "episode" {
					title = matchedProgress.SeriesName
					seasonNumber = matchedProgress.SeasonNumber
					episodeNumber = matchedProgress.EpisodeNumber
					episodeName = matchedProgress.EpisodeName
				} else {
					title = matchedProgress.MovieName
					year = matchedProgress.Year
				}
			}
			if session.ViaShareLink && !session.ShareUpdatedAt.IsZero() {
				position = session.SharePosition
				percent = session.SharePercent
				duration = session.ShareDuration
			}
			// HLS keepalives are the live playback source of truth. History and
			// share progress remain useful as fallback metadata for older clients.
			playbackStatePresent := !session.PlaybackUpdatedAt.IsZero()
			playbackStateFresh := playbackStatePresent && now.Sub(session.PlaybackUpdatedAt) <= heartbeatEndedThreshold
			if playbackStatePresent {
				position = session.PlaybackPosition
				if session.Duration > 0 {
					duration = session.Duration
				}
				if duration > 0 {
					percent = (position / duration) * 100
				}
			}

			hlsStreamData := map[string]interface{}{
				"id":               session.ID,
				"type":             "hls",
				"is_live":          session.IsLive,
				"service_type":     dashboardStreamServiceType(session.IsLive, session.MediaMetadata.SourceServiceType, session.Path, session.OriginalPath),
				"debrid_provider":  dashboardDebridProvider(session.MediaMetadata.SourceServiceType, session.MediaMetadata.DebridProvider, session.Path, session.OriginalPath),
				"path":             session.Path,
				"original_path":    session.OriginalPath,
				"filename":         filename,
				"item_id":          session.MediaMetadata.ItemID,
				"profile_id":       session.ProfileID,
				"profile_name":     session.ProfileName,
				"client_ip":        session.ClientIP,
				"created_at":       session.CreatedAt,
				"last_access":      hlsActivity,
				"duration":         duration,
				"current_position": position,
				"percent_watched":  percent,
				"bytes_streamed":   session.BytesStreamed,
				"throughput_bps":   sampleThroughput(session.BytesStreamed, &session.throughputLastBytes, &session.throughputLastNanos, &session.throughputBps),
				"via_share_link":   session.ViaShareLink,
				"has_dv":           session.HasDV && !session.DVDisabled,
				"has_hdr":          session.HasHDR,
				"dv_profile":       session.DVProfile,
				"segments":         session.SegmentsCreated,
				// Media identification
				"media_type":     mediaType,
				"title":          title,
				"year":           year,
				"season_number":  seasonNumber,
				"episode_number": episodeNumber,
				"episode_name":   episodeName,
				"posterUrl":      posterURL,
				"externalIds":    externalIDs,
			}
			addDashboardDeviceInfo(hlsStreamData, session.ClientID, clientsByID)
			// Prefer fresh progress heartbeats; once they go stale (e.g. a client
			// stops scrobbling after crossing the 90% watched threshold) fall back
			// to raw transport activity so the dashboard keeps advancing via
			// interpolation instead of freezing at the last reported position.
			shareHeartbeatFresh := session.ViaShareLink && !session.ShareUpdatedAt.IsZero() && now.Sub(session.ShareUpdatedAt) <= heartbeatEndedThreshold
			heartbeatFresh := matchedProgress != nil && now.Sub(matchedProgress.UpdatedAt) <= heartbeatEndedThreshold
			if playbackStateFresh {
				if session.PlaybackPaused || session.PlaybackEnded {
					hlsStreamData["is_paused"] = true
				} else if session.PlaybackBuffering {
					hlsStreamData["is_buffering"] = true
				}
			} else if heartbeatFresh {
				if matchedProgress.IsPaused {
					hlsStreamData["is_paused"] = true
				} else if matchedProgress.IsBuffering {
					hlsStreamData["is_buffering"] = true
				}
			} else if shareHeartbeatFresh {
				if session.SharePaused {
					hlsStreamData["is_paused"] = true
				} else if session.ShareBuffering {
					hlsStreamData["is_buffering"] = true
				}
			} else {
				hlsIdleDuration := now.Sub(hlsActivity)
				if hlsIdleDuration > transportHideThreshold {
					session.mu.RUnlock()
					continue // Hidden: transport idle too long
				}
				if hlsIdleDuration > transportPauseThreshold {
					hlsStreamData["is_paused"] = true
				}
			}
			if playbackStateFresh {
				hlsStreamData["last_updated"] = session.PlaybackUpdatedAt
			} else {
				if updatedAt, ok := dashboardProgressUpdatedAt(
					matchedProgress,
					heartbeatFresh,
					session.ShareUpdatedAt,
					shareHeartbeatFresh,
				); ok {
					hlsStreamData["last_updated"] = updatedAt
				}
			}
			streams = append(streams, hlsStreamData)
			session.mu.RUnlock()
		}
		h.hlsManager.mu.RUnlock()
	}

	// Get direct streams from the global tracker. Lingering streams cover the
	// idle gaps between a native player's short range requests; they are listed
	// only while the playback heartbeat is fresh.
	tracker := GetStreamTracker()
	slotStats := tracker.PlaybackSlotStats()
	activeStreams := tracker.GetActiveStreams()
	lingering := make(map[string]bool)
	for _, stream := range tracker.GetLingeringStreams() {
		lingering[stream.ID] = true
		activeStreams = append(activeStreams, stream)
	}
	for _, stream := range activeStreams {
		// Skip streams that don't belong to this account's profiles
		if !isAdmin && !allowedProfileIDs[stream.ProfileID] {
			continue
		}

		// Pause detection: check how long since last byte transfer
		// Match playback progress for position and media identification
		var matchedProgress *models.PlaybackProgress
		if !stream.ViaShareLink {
			matchedProgress = findProgressByMediaMetadata(allProgress, stream.ProfileID, stream.ProfileName, stream.MediaMetadata, nameToUserID)
		}
		var position, percent, duration float64
		mediaType := stream.MediaMetadata.MediaType
		title := stream.MediaMetadata.Title
		if mediaType == "episode" && stream.MediaMetadata.SeriesName != "" {
			title = stream.MediaMetadata.SeriesName
		}
		episodeName := stream.MediaMetadata.EpisodeName
		seasonNumber := stream.MediaMetadata.SeasonNumber
		episodeNumber := stream.MediaMetadata.EpisodeNumber
		year := stream.MediaMetadata.Year
		posterURL := stream.MediaMetadata.PosterURL
		externalIDs := streamExternalIDs(stream.MediaMetadata.ItemID, stream.MediaMetadata.ExternalIDs)

		if matchedProgress != nil {
			position = matchedProgress.Position
			percent = matchedProgress.PercentWatched
			duration = matchedProgress.Duration
			// Media identification
			mediaType = matchedProgress.MediaType
			externalIDs = streamExternalIDs(matchedProgress.ItemID, matchedProgress.ExternalIDs)
			if matchedProgress.MediaType == "episode" {
				title = matchedProgress.SeriesName
				seasonNumber = matchedProgress.SeasonNumber
				episodeNumber = matchedProgress.EpisodeNumber
				episodeName = matchedProgress.EpisodeName
			} else {
				title = matchedProgress.MovieName
				year = matchedProgress.Year
			}
		}
		if stream.ViaShareLink && !stream.ShareUpdatedAt.IsZero() {
			position = stream.SharePosition
			percent = stream.SharePercent
			duration = stream.ShareDuration
		}

		streamIsLive := stream.IsLive || streamMetadataIsLive(stream.MediaMetadata, stream.Path)
		streamData := map[string]interface{}{
			"id":               stream.ID,
			"type":             "direct",
			"is_live":          streamIsLive,
			"service_type":     dashboardStreamServiceType(streamIsLive, stream.MediaMetadata.SourceServiceType, stream.Path),
			"debrid_provider":  dashboardDebridProvider(stream.MediaMetadata.SourceServiceType, stream.MediaMetadata.DebridProvider, stream.Path),
			"path":             stream.Path,
			"filename":         stream.Filename,
			"item_id":          stream.MediaMetadata.ItemID,
			"profile_id":       stream.ProfileID,
			"profile_name":     stream.ProfileName,
			"account_id":       stream.AccountID,
			"client_ip":        stream.ClientIP,
			"created_at":       stream.StartTime,
			"last_access":      stream.LastActivity,
			"duration":         duration,
			"current_position": position,
			"percent_watched":  percent,
			"bytes_streamed":   stream.BytesStreamed,
			"throughput_bps":   stream.ThroughputBps,
			"content_length":   stream.ContentLength,
			"user_agent":       stream.UserAgent,
			"via_share_link":   stream.ViaShareLink,
			// Media identification
			"media_type":     mediaType,
			"title":          title,
			"year":           year,
			"season_number":  seasonNumber,
			"episode_number": episodeNumber,
			"episode_name":   episodeName,
			"posterUrl":      posterURL,
			"externalIds":    externalIDs,
		}
		addDashboardDeviceInfo(streamData, stream.ClientID, clientsByID)
		// Prefer fresh progress heartbeats; once they go stale (e.g. a client
		// stops scrobbling after crossing the 90% watched threshold) fall back to
		// raw transport activity so the dashboard keeps advancing via
		// interpolation instead of freezing at the last reported position.
		shareHeartbeatFresh := stream.ViaShareLink && !stream.ShareUpdatedAt.IsZero() && now.Sub(stream.ShareUpdatedAt) <= heartbeatEndedThreshold
		heartbeatFresh := matchedProgress != nil && now.Sub(matchedProgress.UpdatedAt) <= heartbeatEndedThreshold
		if lingering[stream.ID] && !heartbeatFresh {
			continue
		}
		if heartbeatFresh {
			if matchedProgress.IsPaused {
				streamData["is_paused"] = true
			} else if matchedProgress.IsBuffering {
				streamData["is_buffering"] = true
			}
		} else if shareHeartbeatFresh {
			if stream.SharePaused {
				streamData["is_paused"] = true
			} else if stream.ShareBuffering {
				streamData["is_buffering"] = true
			}
		} else {
			idleDuration := now.Sub(stream.LastActivity)
			if idleDuration > transportHideThreshold {
				continue // Hidden: transport idle too long
			}
			if idleDuration > transportPauseThreshold {
				streamData["is_paused"] = true
			}
		}
		if updatedAt, ok := dashboardProgressUpdatedAt(
			matchedProgress,
			heartbeatFresh,
			stream.ShareUpdatedAt,
			shareHeartbeatFresh,
		); ok {
			streamData["last_updated"] = updatedAt
		}
		streams = append(streams, streamData)
	}

	// Direct-link playbacks: the client streams from the provider, so the row is
	// driven entirely by its heartbeats. Ones already represented by a tracked
	// transport stream or an HLS session are excluded upstream.
	for _, playback := range dashboardDirectLinkPlaybacks(h.hlsManager) {
		if !isAdmin && !allowedProfileIDs[playback.ProfileID] {
			continue
		}
		streams = append(streams, directLinkDashboardRow(playback, userIDToName[playback.ProfileID], clientsByID))
	}

	// A single native player (KSPlayer/ExoPlayer) opens many concurrent/short-lived
	// byte-range connections for one file, each registered as its own tracked stream.
	// Collapse those into one dashboard row per playback so a single playback doesn't
	// appear as several duplicate cards. Keyed identically to the stream-limit slot
	// logic (profile + media), so two distinct profiles watching the same title stay
	// as separate rows.
	streams = mergeDashboardStreamRows(streams)
	applyPlaybackSlotStats(streams, slotStats)

	liveUsage, liveUsageByUser, liveUsageBuckets := h.buildDashboardLiveUsage(isAdmin, scopedUsers, allowedProfileIDs)

	// Build VOD stream usage by account
	vodUsageByAccount := h.buildVODStreamUsage(isAdmin, scopedUsers, allowedProfileIDs)

	// Global VOD stream limit
	var globalVODLimit int
	if h.configManager != nil {
		if cfg, err := h.configManager.Load(); err == nil {
			globalVODLimit = cfg.Playback.MaxConcurrentStreams
		}
	}
	// The slot count the global limit check uses, not the dashboard's merged rows.
	globalVODCurrent := GetStreamTracker().CountPlaybackSlots()

	return json.Marshal(map[string]interface{}{
		"streams":           streams,
		"server_time":       now.UTC(),
		"liveUsage":         liveUsage,
		"liveUsageByUser":   liveUsageByUser,
		"liveUsageBuckets":  liveUsageBuckets,
		"vodUsageByAccount": vodUsageByAccount,
		"globalVODLimit":    globalVODLimit,
		"globalVODCurrent":  globalVODCurrent,
	})
}

// directLinkDashboardRow renders a direct-link playback as a dashboard row.
func directLinkDashboardRow(playback DirectLinkPlayback, profileName string, clientsByID map[string]models.Client) map[string]interface{} {
	meta := playback.MediaMetadata
	percent := 0.0
	if playback.Duration > 0 {
		percent = math.Min(100, playback.Position/playback.Duration*100)
	}
	row := map[string]interface{}{
		"id":               playback.ID,
		"type":             directLinkStreamType,
		"direct_link":      true,
		"is_live":          false,
		"service_type":     dashboardStreamServiceType(false, "", playback.Path),
		"debrid_provider":  dashboardDebridProvider("", "", playback.Path),
		"path":             playback.Path,
		"filename":         playback.Filename,
		"item_id":          meta.ItemID,
		"profile_id":       playback.ProfileID,
		"profile_name":     profileName,
		"account_id":       playback.AccountID,
		"client_ip":        playback.ClientIP,
		"created_at":       playback.StartTime,
		"last_access":      playback.LastHeartbeat,
		"last_updated":     playback.LastHeartbeat,
		"duration":         playback.Duration,
		"current_position": playback.Position,
		"percent_watched":  percent,
		"bytes_streamed":   int64(0),
		"throughput_bps":   int64(0),
		"media_type":       meta.MediaType,
		"title":            meta.Title,
		"year":             meta.Year,
		"season_number":    meta.SeasonNumber,
		"episode_number":   meta.EpisodeNumber,
		"episode_name":     meta.EpisodeName,
		"posterUrl":        meta.PosterURL,
		"externalIds":      streamExternalIDs(meta.ItemID, meta.ExternalIDs),
	}
	if playback.IsPaused {
		row["is_paused"] = true
	} else if playback.IsBuffering {
		row["is_buffering"] = true
	}
	addDashboardDeviceInfo(row, playback.ClientID, clientsByID)
	return row
}

// dashboardProgressUpdatedAt returns an interpolation anchor only for a fresh
// playback heartbeat. A stale progress row may belong to an earlier viewing
// session; exposing that old timestamp makes the dashboard add the entire gap
// to the resume position and can immediately display 100%.
func dashboardProgressUpdatedAt(
	progress *models.PlaybackProgress,
	progressFresh bool,
	shareUpdatedAt time.Time,
	shareFresh bool,
) (time.Time, bool) {
	if shareFresh && !shareUpdatedAt.IsZero() {
		return shareUpdatedAt, true
	}
	if progressFresh && progress != nil && !progress.UpdatedAt.IsZero() {
		return progress.UpdatedAt, true
	}
	return time.Time{}, false
}

// mergeDashboardStreamRows collapses dashboard stream entries that represent the
// same playback (same profile + media item) into a single row. Native players open
// multiple concurrent byte-range connections per file, each tracked separately; this
// dedupes them so the dashboard shows one card per playback. The grouping key matches
// streamSlotKey so it is consistent with the stream-limit accounting.
//
// For each group the most-recently-active entry is kept as the representative (so its
// progress/state/position are the freshest), while bytes transferred and throughput
// are summed across all member connections to reflect the true aggregate.
// applyPlaybackSlotStats replaces each direct row's per-request bytes and
// throughput with its playback's totals across range requests.
func applyPlaybackSlotStats(rows []map[string]interface{}, stats map[string]PlaybackSlotStats) {
	str := func(m map[string]interface{}, k string) string {
		v, _ := m[k].(string)
		return v
	}
	for _, row := range rows {
		if str(row, "type") != "direct" {
			continue
		}
		key := streamSlotKey(str(row, "profile_id"), str(row, "profile_name"), str(row, "client_ip"), str(row, "media_type"), str(row, "item_id"), str(row, "path"))
		if st, ok := stats[key]; ok {
			row["bytes_streamed"] = st.BytesStreamed
			row["throughput_bps"] = st.ThroughputBps
		}
	}
}

func mergeDashboardStreamRows(rows []map[string]interface{}) []map[string]interface{} {
	if len(rows) <= 1 {
		return rows
	}

	str := func(m map[string]interface{}, k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	num := func(m map[string]interface{}, k string) int64 {
		switch v := m[k].(type) {
		case int64:
			return v
		case int:
			return int64(v)
		case float64:
			return int64(v)
		}
		return 0
	}
	activityOf := func(m map[string]interface{}) time.Time {
		for _, k := range []string{"last_updated", "last_access", "created_at"} {
			if t, ok := m[k].(time.Time); ok && !t.IsZero() {
				return t
			}
		}
		return time.Time{}
	}
	rowKey := func(m map[string]interface{}) string {
		key := streamSlotKey(str(m, "profile_id"), str(m, "profile_name"), str(m, "client_ip"), str(m, "media_type"), str(m, "item_id"), str(m, "path"))
		if key == "" {
			return str(m, "id")
		}
		return key
	}

	order := make([]string, 0, len(rows))
	groups := make(map[string][]map[string]interface{})
	for _, row := range rows {
		key := rowKey(row)
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], row)
	}

	merged := make([]map[string]interface{}, 0, len(order))
	for _, key := range order {
		group := groups[key]
		if len(group) == 1 {
			merged = append(merged, group[0])
			continue
		}

		// Representative = most-recently-active member.
		rep := group[0]
		repAct := activityOf(rep)
		var totalBytes, totalThroughput int64
		viaShareLink := false
		for _, member := range group {
			totalBytes += num(member, "bytes_streamed")
			totalThroughput += num(member, "throughput_bps")
			if shared, ok := member["via_share_link"].(bool); ok && shared {
				viaShareLink = true
			}
			if act := activityOf(member); act.After(repAct) {
				rep = member
				repAct = act
			}
		}

		rep["bytes_streamed"] = totalBytes
		rep["throughput_bps"] = totalThroughput
		rep["connection_count"] = len(group)
		if viaShareLink {
			rep["via_share_link"] = true
		}
		merged = append(merged, rep)
	}
	return merged
}

func streamMetadataIsLive(meta StreamMediaMetadata, path string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(meta.MediaType))
	if mediaType == "live" || mediaType == "livetv" || mediaType == "live-tv" || mediaType == "channel" || mediaType == "channels" {
		return true
	}

	itemID := strings.ToLower(strings.TrimSpace(meta.ItemID))
	return strings.Contains(itemID, "/live/") || strings.Contains(strings.ToLower(strings.TrimSpace(path)), "/live/")
}

// dashboardStreamServiceType returns the playback source category shown by the
// active-stream dashboard. Live TV is intentionally labelled "stream" while
// VOD paths resolve to the two searchable playback services.
func dashboardStreamServiceType(isLive bool, sourceServiceType string, paths ...string) string {
	if isLive {
		return "stream"
	}
	if serviceType := normalizeStreamSourceServiceType(sourceServiceType); serviceType != "" {
		return serviceType
	}
	for _, sourcePath := range paths {
		normalized := strings.ToLower(strings.TrimSpace(sourcePath))
		normalized = strings.TrimPrefix(normalized, "/")
		normalized = strings.TrimPrefix(normalized, "webdav/")
		switch {
		case strings.HasPrefix(normalized, "localmedia:"):
			return "local"
		case strings.HasPrefix(normalized, "plexmedia:"):
			return "plex"
		case strings.HasPrefix(normalized, "jellyfinmedia:"):
			return "jellyfin"
		case strings.HasPrefix(normalized, "debrid/") || strings.Contains(normalized, "/debrid/"):
			return "debrid"
		}
	}
	return "usenet"
}

// dashboardDebridProvider prefers provider metadata carried by the playback
// request, then falls back to the provider segment in canonical debrid paths.
func dashboardDebridProvider(sourceServiceType, explicitProvider string, paths ...string) string {
	if normalizeStreamSourceServiceType(sourceServiceType) != "debrid" && dashboardStreamServiceType(false, sourceServiceType, paths...) != "debrid" {
		return ""
	}
	if provider := normalizeStreamDebridProvider(explicitProvider); provider != "" {
		return provider
	}

	for _, sourcePath := range paths {
		candidate := strings.TrimSpace(sourcePath)
		if parsed, err := url.Parse(candidate); err == nil && parsed.Path != "" {
			candidate = parsed.Path
		}
		normalized := "/" + strings.TrimLeft(strings.ToLower(candidate), "/")
		marker := "/debrid/"
		index := strings.Index(normalized, marker)
		if index < 0 {
			continue
		}
		provider := strings.SplitN(normalized[index+len(marker):], "/", 2)[0]
		switch strings.NewReplacer("-", "", "_", "", " ", "").Replace(provider) {
		case "realdebrid":
			return "realdebrid"
		case "torbox":
			return "torbox"
		case "alldebrid":
			return "alldebrid"
		case "premiumize":
			return "premiumize"
		case "torrin":
			return "torrin"
		default:
			return provider
		}
	}
	return ""
}

func streamExternalIDs(itemID string, ids map[string]string) map[string]string {
	merged := make(map[string]string)
	for key, value := range ids {
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if key != "" && value != "" {
			merged[key] = value
		}
	}

	trimmedItemID := strings.TrimSpace(itemID)
	parts := strings.Split(strings.ToLower(trimmedItemID), ":")
	if len(parts) >= 3 {
		switch parts[0] {
		case "tmdb":
			if merged["tmdb"] == "" {
				merged["tmdb"] = parts[2]
			}
		case "tvdb":
			if merged["tvdb"] == "" {
				merged["tvdb"] = parts[2]
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(trimmedItemID), "tt") && merged["imdb"] == "" {
		merged["imdb"] = trimmedItemID
	}

	if len(merged) == 0 {
		return nil
	}
	return merged
}

// GetStreams returns active streams as JSON
func (h *AdminUIHandler) GetStreams(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	w.Header().Set("Content-Type", "application/json")
	data, err := h.buildStreamsPayload(isAdmin, accountID)
	if err != nil {
		http.Error(w, `{"error":"Failed to build streams payload"}`, http.StatusInternalServerError)
		return
	}
	w.Write(data)
}

type dashboardRecentWatchItem struct {
	Title          string    `json:"title"`
	Subtitle       string    `json:"subtitle,omitempty"`
	MediaType      string    `json:"mediaType"`
	ArtworkURL     string    `json:"artworkUrl,omitempty"`
	ArtworkType    string    `json:"artworkType,omitempty"`
	ProfileID      string    `json:"profileId"`
	ProfileName    string    `json:"profileName"`
	ProfileColor   string    `json:"profileColor,omitempty"`
	WatchedAt      time.Time `json:"watchedAt"`
	WatchedSeconds float64   `json:"watchedSeconds,omitempty"`
	Source         string    `json:"source,omitempty"`
}

// includeMarkedWatches reports whether a history listing should include items
// only marked watched by hand (source=all). By default listings show real
// viewings: played here or synced from a service where they were watched.
func includeMarkedWatches(r *http.Request) bool {
	return r.URL.Query().Get("source") == "all"
}

type dashboardWatchTimeStats struct {
	WeekSeconds    float64                      `json:"weekSeconds"`
	MonthSeconds   float64                      `json:"monthSeconds"`
	EverSeconds    float64                      `json:"everSeconds"`
	MovieSeconds   float64                      `json:"movieSeconds"`
	EpisodeSeconds float64                      `json:"episodeSeconds"`
	LiveSeconds    float64                      `json:"liveSeconds"`
	OtherSeconds   float64                      `json:"otherSeconds"`
	ByRange        dashboardWatchTimeRangeStats `json:"byRange"`
	HasTracked     bool                         `json:"hasTracked"`
}

type dashboardWatchTimeRangeStats struct {
	Week  dashboardWatchTimeTypeStats `json:"week"`
	Month dashboardWatchTimeTypeStats `json:"month"`
	Ever  dashboardWatchTimeTypeStats `json:"ever"`
}

type dashboardWatchTimeTypeStats struct {
	TotalSeconds   float64 `json:"totalSeconds"`
	MovieSeconds   float64 `json:"movieSeconds"`
	EpisodeSeconds float64 `json:"episodeSeconds"`
	LiveSeconds    float64 `json:"liveSeconds"`
	OtherSeconds   float64 `json:"otherSeconds"`
}

type dashboardUsenetProviderActivity struct {
	ProviderID           string  `json:"providerId"`
	Host                 string  `json:"host"`
	State                string  `json:"state"`
	AcquiredConnections  int32   `json:"acquiredConnections"`
	AvailableConnections int32   `json:"availableConnections"`
	MaxConnections       int32   `json:"maxConnections"`
	DownloadedBytes      int64   `json:"downloadedBytes"`
	ArticlesRetrieved    int64   `json:"articlesRetrieved"`
	SuccessRate          float64 `json:"successRate"`
}

type dashboardUsenetActivity struct {
	Available         bool                              `json:"available"`
	ActiveReaders     int64                             `json:"activeReaders"`
	ActiveSegments    int64                             `json:"activeSegments"`
	EstimatedMemoryMB int64                             `json:"estimatedMemoryMB"`
	RecentBytesPerSec float64                           `json:"recentBytesPerSec"`
	Providers         []dashboardUsenetProviderActivity `json:"providers"`
	Usages            []internalusenet.ActivityUsage    `json:"usages"`
}

type dashboardProfileOption struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

type dashboardRecentWatchSource struct {
	item         models.WatchHistoryItem
	profileID    string
	profileName  string
	profileColor string
}

// GetDashboardStats returns scoped account/profile watch stats for the status page.
func (h *AdminUIHandler) GetDashboardStats(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	w.Header().Set("Content-Type", "application/json")

	if h.historyService == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"recent":         []dashboardRecentWatchItem{},
			"watchTime":      dashboardWatchTimeStats{},
			"usenetActivity": h.dashboardUsenetActivity(),
		})
		return
	}

	usersList := h.getScopedUsers(isAdmin, accountID)
	profiles := make([]dashboardProfileOption, 0, len(usersList))
	for _, user := range usersList {
		profileName := user.Name
		if profileName == "" {
			profileName = user.ID
		}
		profiles = append(profiles, dashboardProfileOption{
			ID:    user.ID,
			Name:  profileName,
			Color: user.Color,
		})
	}
	watchUsers := filterDashboardStatsUsers(usersList, strings.TrimSpace(r.URL.Query().Get("profileId")))
	watchMediaType := normalizeDashboardWatchMediaType(r.URL.Query().Get("mediaType"))
	now := time.Now().UTC()
	weekCutoff := now.AddDate(0, 0, -7)
	monthCutoff := now.AddDate(0, -1, 0)

	recentSources := make([]dashboardRecentWatchSource, 0, 16)
	watchTime := dashboardWatchTimeStats{}
	includeMarked := includeMarkedWatches(r)

	for _, user := range usersList {
		profileName := user.Name
		if profileName == "" {
			profileName = user.ID
		}

		items, err := h.historyService.ListWatchHistory(user.ID)
		if err == nil {
			watched := make([]models.WatchHistoryItem, 0, len(items))
			for _, item := range items {
				if !item.Watched {
					continue
				}
				watched = append(watched, item)
			}
			// Collapse the same watch recorded under multiple identifier forms
			// (absolute vs seasonal episode numbering, tmdb- vs tvdb-form IDs) so a
			// single watch yields one card with the seasonal episode form.
			recentItems := history.DedupeWatchHistory(watched)
			if !includeMarked {
				recentItems = history.FilterRealWatches(recentItems)
			}
			for _, item := range recentItems {
				recentSources = append(recentSources, dashboardRecentWatchSource{
					item:         item,
					profileID:    user.ID,
					profileName:  profileName,
					profileColor: user.Color,
				})
			}
		}
	}

	watchUserIDs := make(map[string]bool, len(watchUsers))
	for _, user := range watchUsers {
		watchUserIDs[user.ID] = true
	}
	for _, user := range usersList {
		if !watchUserIDs[user.ID] {
			continue
		}
		items, err := h.historyService.ListWatchHistory(user.ID)
		if err == nil {
			for _, item := range items {
				if !item.Watched {
					continue
				}
				if !dashboardWatchMediaTypeMatches(item.MediaType, watchMediaType) {
					continue
				}
				addDashboardWatchSeconds(&watchTime, item.MediaType, item.WatchedSeconds, item.WatchedAt, weekCutoff, monthCutoff)
			}
		}

		progressItems, err := h.historyService.ListPlaybackProgress(user.ID)
		if err == nil {
			for _, progress := range progressItems {
				if !dashboardWatchMediaTypeMatches(progress.MediaType, watchMediaType) {
					continue
				}
				addDashboardWatchSeconds(&watchTime, progress.MediaType, progress.WatchedSeconds, progress.UpdatedAt, weekCutoff, monthCutoff)
			}
		}
	}

	sort.Slice(recentSources, func(i, j int) bool {
		if recentSources[i].item.WatchedAt.Equal(recentSources[j].item.WatchedAt) {
			return dashboardHistoryTitle(recentSources[i].item) < dashboardHistoryTitle(recentSources[j].item)
		}
		return recentSources[i].item.WatchedAt.After(recentSources[j].item.WatchedAt)
	})
	if len(recentSources) > 5 {
		recentSources = recentSources[:5]
	}

	recent := make([]dashboardRecentWatchItem, 0, len(recentSources))
	for _, source := range recentSources {
		artworkURL, artworkType := h.dashboardRecentArtworkURL(r.Context(), source.item)
		recent = append(recent, dashboardRecentWatchItem{
			Title:          dashboardHistoryTitle(source.item),
			Subtitle:       dashboardHistorySubtitle(source.item),
			MediaType:      source.item.MediaType,
			ArtworkURL:     artworkURL,
			ArtworkType:    artworkType,
			ProfileID:      source.profileID,
			ProfileName:    source.profileName,
			ProfileColor:   source.profileColor,
			WatchedAt:      source.item.WatchedAt,
			WatchedSeconds: source.item.WatchedSeconds,
			Source:         source.item.Source,
		})
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"recent":         recent,
		"watchTime":      watchTime,
		"profiles":       profiles,
		"usenetActivity": h.dashboardUsenetActivity(),
	})
}

func (h *AdminUIHandler) dashboardUsenetActivity() dashboardUsenetActivity {
	activity := internalusenet.ActivityStats()
	result := dashboardUsenetActivity{
		ActiveReaders:     activity.ActiveReaders,
		ActiveSegments:    activity.ActiveSegments,
		EstimatedMemoryMB: activity.EstimatedMemoryMB,
		Usages:            activity.Usages,
	}

	if h.usenetPoolManager == nil || !h.usenetPoolManager.HasPool() {
		return result
	}

	cp, err := h.usenetPoolManager.GetPool()
	if err != nil || cp == nil {
		return result
	}

	snapshot := cp.GetMetricsSnapshot()
	result.Available = true
	result.RecentBytesPerSec = h.usenetSpeed.sample(time.Now(), snapshot.BytesDownloaded)
	result.Providers = make([]dashboardUsenetProviderActivity, 0, len(snapshot.ProviderMetrics))
	for _, p := range snapshot.ProviderMetrics {
		available := p.MaxConnections - p.ActiveConnections
		if available < 0 {
			available = 0
		}
		var successRate float64
		if attempts := p.ArticlesDownloaded + p.TotalErrors; attempts > 0 {
			successRate = float64(p.ArticlesDownloaded) / float64(attempts) * 100
		}
		result.Providers = append(result.Providers, dashboardUsenetProviderActivity{
			ProviderID:           p.Host,
			Host:                 p.Host,
			State:                p.State,
			AcquiredConnections:  int32(p.ActiveConnections),
			AvailableConnections: int32(available),
			MaxConnections:       int32(p.MaxConnections),
			DownloadedBytes:      p.BytesDownloaded,
			ArticlesRetrieved:    p.ArticlesDownloaded,
			SuccessRate:          successRate,
		})
	}
	sort.Slice(result.Providers, func(i, j int) bool {
		if result.Providers[i].AcquiredConnections == result.Providers[j].AcquiredConnections {
			return result.Providers[i].Host < result.Providers[j].Host
		}
		return result.Providers[i].AcquiredConnections > result.Providers[j].AcquiredConnections
	})

	return result
}

func filterDashboardStatsUsers(usersList []models.User, profileID string) []models.User {
	if profileID == "" || profileID == "all" {
		return usersList
	}
	for _, user := range usersList {
		if user.ID == profileID {
			return []models.User{user}
		}
	}
	return usersList
}

func normalizeDashboardWatchMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies":
		return "movie"
	case "episode", "episodes":
		return "episode"
	case "live", "livetv", "live-tv", "channel", "channels":
		return "live"
	default:
		return ""
	}
}

func dashboardWatchMediaTypeMatches(itemMediaType, filter string) bool {
	if filter == "" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(itemMediaType), filter)
}

func addDashboardWatchSeconds(stats *dashboardWatchTimeStats, mediaType string, seconds float64, at time.Time, weekCutoff, monthCutoff time.Time) {
	if seconds <= 0 {
		return
	}
	stats.HasTracked = true
	stats.EverSeconds += seconds
	addDashboardWatchTypeSeconds(&stats.ByRange.Ever, mediaType, seconds)
	stats.MovieSeconds = stats.ByRange.Ever.MovieSeconds
	stats.EpisodeSeconds = stats.ByRange.Ever.EpisodeSeconds
	stats.LiveSeconds = stats.ByRange.Ever.LiveSeconds
	stats.OtherSeconds = stats.ByRange.Ever.OtherSeconds
	if !at.IsZero() {
		t := at.UTC()
		if !t.Before(weekCutoff) {
			stats.WeekSeconds += seconds
			addDashboardWatchTypeSeconds(&stats.ByRange.Week, mediaType, seconds)
		}
		if !t.Before(monthCutoff) {
			stats.MonthSeconds += seconds
			addDashboardWatchTypeSeconds(&stats.ByRange.Month, mediaType, seconds)
		}
	}
}

func addDashboardWatchTypeSeconds(stats *dashboardWatchTimeTypeStats, mediaType string, seconds float64) {
	stats.TotalSeconds += seconds
	switch normalizeDashboardWatchMediaType(mediaType) {
	case "movie":
		stats.MovieSeconds += seconds
	case "episode":
		stats.EpisodeSeconds += seconds
	case "live":
		stats.LiveSeconds += seconds
	default:
		stats.OtherSeconds += seconds
	}
}

func dashboardHistoryTitle(item models.WatchHistoryItem) string {
	if item.MediaType == "episode" && item.SeriesName != "" {
		return item.SeriesName
	}
	if item.Name != "" {
		return item.Name
	}
	if item.SeriesName != "" {
		return item.SeriesName
	}
	return item.ItemID
}

func dashboardHistorySubtitle(item models.WatchHistoryItem) string {
	if item.MediaType != "episode" {
		if item.Year > 0 {
			return strconv.Itoa(item.Year)
		}
		return ""
	}
	episode := ""
	if item.SeasonNumber > 0 || item.EpisodeNumber > 0 {
		episode = fmt.Sprintf("S%02dE%02d", item.SeasonNumber, item.EpisodeNumber)
	}
	if item.Name != "" && item.SeriesName != "" {
		if episode != "" {
			return episode + " - " + item.Name
		}
		return item.Name
	}
	return episode
}

func (h *AdminUIHandler) dashboardRecentArtworkURL(ctx context.Context, item models.WatchHistoryItem) (string, string) {
	if h.metadataService == nil {
		return "", ""
	}
	switch item.MediaType {
	case "movie":
		title, err := h.metadataService.MovieDetails(ctx, dashboardMovieDetailsQuery(item))
		if err != nil || title == nil {
			return "", ""
		}
		return dashboardLandscapeTitleArtwork(*title), "movie"
	case "episode":
		details, err := h.metadataService.SeriesDetails(ctx, dashboardSeriesDetailsQuery(item))
		if err != nil || details == nil {
			return "", ""
		}
		if imageURL := dashboardEpisodeImageURL(*details, item.SeasonNumber, item.EpisodeNumber); imageURL != "" {
			return imageURL, "episode"
		}
		return dashboardLandscapeTitleArtwork(details.Title), "series"
	default:
		return "", ""
	}
}

func dashboardMovieDetailsQuery(item models.WatchHistoryItem) models.MovieDetailsQuery {
	tmdbID, tvdbID, imdbID := dashboardHistoryIDs(item)
	return models.MovieDetailsQuery{
		TitleID: item.ItemID,
		Name:    item.Name,
		Year:    item.Year,
		IMDBID:  imdbID,
		TMDBID:  tmdbID,
		TVDBID:  tvdbID,
	}
}

func dashboardSeriesDetailsQuery(item models.WatchHistoryItem) models.SeriesDetailsQuery {
	tmdbID, tvdbID, imdbID := dashboardHistoryIDs(item)
	name := item.SeriesName
	if name == "" {
		name = item.Name
	}
	return models.SeriesDetailsQuery{
		TitleID: item.SeriesID,
		Name:    name,
		Year:    item.Year,
		IMDBID:  imdbID,
		TMDBID:  tmdbID,
		TVDBID:  tvdbID,
	}
}

func dashboardHistoryIDs(item models.WatchHistoryItem) (tmdbID, tvdbID int64, imdbID string) {
	for key, value := range item.ExternalIDs {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "tmdb":
			tmdbID = parseDashboardInt64(value)
		case "tvdb":
			tvdbID = parseDashboardInt64(value)
		case "imdb":
			imdbID = strings.TrimSpace(value)
		}
	}
	if tmdbID == 0 {
		tmdbID = dashboardIDFromStructuredID(item.ItemID, "tmdb")
	}
	if tvdbID == 0 {
		tvdbID = dashboardIDFromStructuredID(item.ItemID, "tvdb")
	}
	if tvdbID == 0 {
		tvdbID = dashboardIDFromStructuredID(item.SeriesID, "tvdb")
	}
	if tmdbID == 0 {
		tmdbID = dashboardIDFromStructuredID(item.SeriesID, "tmdb")
	}
	if imdbID == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(item.ItemID)), "tt") {
		imdbID = strings.TrimSpace(item.ItemID)
	}
	return tmdbID, tvdbID, imdbID
}

func dashboardIDFromStructuredID(id, provider string) int64 {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(id)), ":")
	if len(parts) < 2 || parts[0] != provider {
		return 0
	}
	return parseDashboardInt64(parts[len(parts)-1])
}

func parseDashboardInt64(value string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return n
}

func dashboardEpisodeImageURL(details models.SeriesDetails, seasonNumber, episodeNumber int) string {
	for _, season := range details.Seasons {
		if season.Number != seasonNumber {
			continue
		}
		for _, episode := range season.Episodes {
			if episode.EpisodeNumber == episodeNumber && episode.Image != nil && strings.TrimSpace(episode.Image.URL) != "" {
				return episode.Image.URL
			}
		}
	}
	return ""
}

func dashboardLandscapeTitleArtwork(title models.Title) string {
	if title.TextBackdrop != nil && strings.TrimSpace(title.TextBackdrop.URL) != "" {
		return title.TextBackdrop.URL
	}
	if title.Backdrop != nil && strings.TrimSpace(title.Backdrop.URL) != "" {
		return title.Backdrop.URL
	}
	for _, image := range title.Backdrops {
		if strings.TrimSpace(image.URL) != "" {
			return image.URL
		}
	}
	if title.TextPoster != nil && strings.TrimSpace(title.TextPoster.URL) != "" {
		return title.TextPoster.URL
	}
	if title.Poster != nil && strings.TrimSpace(title.Poster.URL) != "" {
		return title.Poster.URL
	}
	return ""
}

// hlsTerminateGrace is how long a terminated HLS session survives so a
// heartbeat (every 10 s) can stop its player before the session is removed.
const hlsTerminateGrace = 15 * time.Second

// TerminateStream stops an active stream from the admin/account dashboard.
func (h *AdminUIHandler) TerminateStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	vars := mux.Vars(r)
	streamID := strings.TrimSpace(vars["streamID"])
	if streamID == "" {
		http.Error(w, `{"error":"missing stream ID"}`, http.StatusBadRequest)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if h.hlsManager != nil {
		session, exists := h.hlsManager.GetSession(streamID)
		if exists {
			session.mu.RLock()
			profileID := session.ProfileID
			profileName := session.ProfileName
			mediaType := session.MediaMetadata.MediaType
			itemID := session.MediaMetadata.ItemID
			meta := session.MediaMetadata
			session.mu.RUnlock()

			if !isAdmin && !h.profileBelongsToAccount(profileID, accountID) {
				http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
				return
			}

			// Players that don't heartbeat (live TV) or ignore the stop never
			// leave on their own, so the session is torn down after a grace that
			// lets a heartbeat stop a well-behaved player cleanly first. Live
			// players don't heartbeat, so a live session goes straight away and its
			// channel is blocked: the player's automatic retune is refused.
			grace := time.Duration(0)
			if GetStreamTracker().MarkStopLivePlayback(profileID, profileName, meta) {
				log.Printf("[admin-ui] blocked live channel of HLS stream %s", streamID)
			} else if GetStreamTracker().MarkStopPlaybackForProfileMedia(profileID, profileName, mediaType, itemID) {
				log.Printf("[admin-ui] marked HLS stream %s to stop on heartbeat", streamID)
				grace = hlsTerminateGrace
			}
			manager := h.hlsManager
			time.AfterFunc(grace, func() {
				if _, still := manager.GetSession(streamID); still {
					log.Printf("[admin-ui] tearing down terminated HLS stream %s", streamID)
					manager.CleanupSession(streamID)
				}
			})

			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"terminated": true,
				"id":         streamID,
				"type":       "hls",
			})
			return
		}
	}

	tracker := GetStreamTracker()
	if playback, ok := tracker.GetDirectLinkPlayback(streamID); ok {
		if !isAdmin && playback.AccountID != accountID && !h.profileBelongsToAccount(playback.ProfileID, accountID) {
			http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
			return
		}
		// The backend has no transport to cut; the client is told to stop on
		// its next heartbeat.
		if !tracker.MarkStopPlaybackForProfileMedia(playback.ProfileID, "", playback.MediaMetadata.MediaType, playback.MediaMetadata.ItemID) {
			http.Error(w, `{"error":"stream cannot be controlled"}`, http.StatusBadRequest)
			return
		}
		log.Printf("[admin-ui] marked direct-link playback %s to stop on heartbeat", streamID)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"terminated": true,
			"id":         streamID,
			"type":       directLinkStreamType,
		})
		return
	}

	stream, exists := tracker.GetStream(streamID)
	lingering := false
	if !exists {
		// Native players read in short range requests; between two of them
		// the dashboard lists the request that just ended.
		stream, exists = tracker.GetEndedStream(streamID)
		lingering = exists
	}
	if !exists {
		http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
		return
	}

	if !isAdmin && stream.AccountID != accountID && !h.profileBelongsToAccount(stream.ProfileID, accountID) {
		http.Error(w, `{"error":"stream not found"}`, http.StatusNotFound)
		return
	}

	// Stop the playback, not only this request: a player that only loses
	// its connection opens the next range request.
	marked := tracker.MarkStopPlayback(streamID)
	if !lingering && tracker.TerminateStream(streamID) {
		log.Printf("[admin-ui] terminated direct stream transport %s", streamID)

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"terminated": true,
			"id":         streamID,
			"type":       "direct",
		})
		return
	}

	if !marked {
		http.Error(w, `{"error":"stream cannot be controlled"}`, http.StatusBadRequest)
		return
	}
	log.Printf("[admin-ui] marked direct stream %s to stop on heartbeat", streamID)

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"terminated": true,
		"id":         streamID,
		"type":       "direct",
	})
}

// GetStreamsSSE streams active streams data via Server-Sent Events every 5 seconds.
func (h *AdminUIHandler) GetStreamsSSE(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"Streaming not supported"}`, http.StatusInternalServerError)
		return
	}

	// Send initial snapshot immediately
	data, err := h.buildStreamsPayload(isAdmin, accountID)
	if err == nil {
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			data, err := h.buildStreamsPayload(isAdmin, accountID)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// cleanFilenameForProgressMatch removes common filename artifacts for matching against media titles.
// Used for both filenames and media title strings, so only strips known video file extensions
// rather than using filepath.Ext (which misinterprets dots in titles like "Dr. STONE").
func cleanFilenameForProgressMatch(name string) string {
	if name == "" {
		return ""
	}
	// Remove known video file extensions only (filepath.Ext misinterprets dots in titles)
	for _, ext := range []string{".mkv", ".mp4", ".avi", ".ts", ".m4v", ".webm", ".mov", ".wmv", ".flv"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			name = name[:len(name)-len(ext)]
			break
		}
	}
	// Replace common separators with spaces
	name = strings.ReplaceAll(name, ".", " ")
	name = strings.ReplaceAll(name, "_", " ")
	name = strings.ReplaceAll(name, "-", " ")
	// Lowercase for comparison
	name = strings.ToLower(name)
	// Remove common quality/codec indicators
	for _, pattern := range []string{"1080p", "720p", "2160p", "4k", "bluray", "webrip", "webdl", "web dl", "hdtv", "x264", "x265", "hevc", "h264", "h265", "aac", "dts", "atmos", "truehd", "remux", "hybrid", "hdr", "ddp", "dv"} {
		name = strings.ReplaceAll(name, pattern, "")
	}
	// Collapse multiple spaces
	for strings.Contains(name, "  ") {
		name = strings.ReplaceAll(name, "  ", " ")
	}
	return strings.TrimSpace(name)
}

// ProxyHealth proxies health check requests to avoid CORS issues
func (h *AdminUIHandler) ProxyHealth(w http.ResponseWriter, r *http.Request) {
	// Since we're now running in the same process, we can just return OK
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      200,
		"ok":          true,
		"duration_ms": 0,
	})
}

func (h *AdminUIHandler) getStatus(settings config.Settings) AdminStatus {
	status := AdminStatus{
		BackendReachable: true, // We're in the same process
		Timestamp:        time.Now(),
		StartedAt:        processStartTime.UTC(),
		UptimeSeconds:    time.Since(processStartTime).Seconds(),
	}

	// Calculate usenet total connections
	for _, p := range settings.Usenet {
		if p.Enabled {
			status.UsenetTotal += p.Connections
		}
	}

	// Check debrid providers
	enabledDebrid := 0
	for _, p := range settings.Streaming.DebridProviders {
		if p.Enabled {
			enabledDebrid++
		}
	}
	if enabledDebrid > 0 {
		status.DebridStatus = fmt.Sprintf("%d provider(s) configured", enabledDebrid)
	} else {
		status.DebridStatus = "No providers enabled"
	}

	return status
}

// GetDebridStatus returns account/subscription info for all configured debrid providers
func (h *AdminUIHandler) GetDebridStatus(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings",
		})
		return
	}

	type ProviderStatus struct {
		Name          string `json:"name"`
		Provider      string `json:"provider"`
		Enabled       bool   `json:"enabled"`
		HasAPIKey     bool   `json:"has_api_key"`
		Username      string `json:"username,omitempty"`
		Email         string `json:"email,omitempty"`
		PremiumActive bool   `json:"premium_active"`
		ExpiresAt     string `json:"expires_at,omitempty"`
		DaysRemaining int    `json:"days_remaining,omitempty"`
		IsLifetime    bool   `json:"is_lifetime,omitempty"`
		Error         string `json:"error,omitempty"`
	}

	providers := make([]ProviderStatus, 0, len(settings.Streaming.DebridProviders))

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	for _, p := range settings.Streaming.DebridProviders {
		status := ProviderStatus{
			Name:      p.Name,
			Provider:  p.Provider,
			Enabled:   p.Enabled,
			HasAPIKey: p.APIKey != "",
		}

		if !p.Enabled {
			providers = append(providers, status)
			continue
		}

		if p.APIKey != "" {
			// Fetch account info only for enabled providers, through the
			// provider's proxy when it has one.
			type accountInfoProvider interface {
				GetAccountInfo(ctx context.Context) (*debrid.AccountInfo, error)
			}
			client, err := debrid.NewProviderFromSettings(p)
			if err != nil {
				status.Error = err.Error()
			} else if infoClient, ok := client.(accountInfoProvider); ok {
				if info, err := infoClient.GetAccountInfo(ctx); err == nil {
					status.Username = info.Username
					status.Email = info.Email
					status.PremiumActive = info.PremiumActive
					status.IsLifetime = info.IsLifetime
					if info.ExpiresAt != nil {
						status.ExpiresAt = info.ExpiresAt.Format("2006-01-02")
						status.DaysRemaining = info.DaysRemaining
					}
				} else {
					status.Error = err.Error()
				}
			}
		}

		providers = append(providers, status)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"providers": providers,
	})
}

// GetUserSettings returns user-specific settings as JSON
func (h *AdminUIHandler) GetUserSettings(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	if userID == "" {
		http.Error(w, "userId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, userID); !ok {
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("raw")), "true") {
		userSettings, err := h.userSettingsService.Get(userID)
		if err != nil {
			http.Error(w, "Failed to load user settings", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if userSettings == nil {
			json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
			scopeUserLiveSettings(userSettings, h.configManager, userID, accountID, false)
		}
		json.NewEncoder(w).Encode(userSettings)
		return
	}

	// Get global settings as defaults
	globalSettings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load global settings", http.StatusInternalServerError)
		return
	}
	maxStreams := globalSettings.Live.MaxStreams
	if maxStreams < 0 {
		maxStreams = 0
	}

	shelves := convertShelves(globalSettings.HomeShelves.Shelves)

	defaults := models.UserSettings{
		Playback: models.PlaybackSettings{
			PreferredPlayer:             globalSettings.Playback.PreferredPlayer,
			PreferredAudioLanguage:      globalSettings.Playback.PreferredAudioLanguage,
			PreferredSubtitleLanguage:   globalSettings.Playback.PreferredSubtitleLanguage,
			AllowedTrackLanguages:       models.StringSlicePtr(globalSettings.Playback.AllowedTrackLanguages),
			PreferredSubtitleMode:       globalSettings.Playback.PreferredSubtitleMode,
			PauseWhenAppInactive:        models.BoolPtr(globalSettings.Playback.PauseWhenAppInactive),
			UseLoadingScreen:            models.BoolPtr(globalSettings.Playback.UseLoadingScreen),
			SubtitleSize:                globalSettings.Playback.SubtitleSize,
			SubtitleColor:               globalSettings.Playback.SubtitleColor,
			SubtitleOpacity:             models.FloatPtr(globalSettings.Playback.SubtitleOpacity),
			SubtitleFont:                models.StringPtr(globalSettings.Playback.SubtitleFont),
			SubtitleBold:                models.BoolPtr(globalSettings.Playback.SubtitleBold),
			SubtitleOutlineEnabled:      models.BoolPtr(globalSettings.Playback.SubtitleOutlineEnabled),
			SubtitleOutlineColor:        globalSettings.Playback.SubtitleOutlineColor,
			SubtitleOutlineWeight:       models.FloatPtr(globalSettings.Playback.SubtitleOutlineWeight),
			SubtitleBackgroundEnabled:   models.BoolPtr(globalSettings.Playback.SubtitleBackgroundEnabled),
			SubtitleBackgroundColor:     globalSettings.Playback.SubtitleBackgroundColor,
			SubtitleBackgroundOpacity:   models.FloatPtr(globalSettings.Playback.SubtitleBackgroundOpacity),
			SeekForwardSeconds:          globalSettings.Playback.SeekForwardSeconds,
			SeekBackwardSeconds:         globalSettings.Playback.SeekBackwardSeconds,
			ForceAACTranscoding:         models.BoolPtr(globalSettings.Playback.ForceAACTranscoding),
			AutoPlayTrailersTV:          models.BoolPtr(globalSettings.Playback.AutoPlayTrailersTV),
			RewindOnResumeFromPause:     models.IntPtr(globalSettings.Playback.RewindOnResumeFromPause),
			RewindOnPlaybackStart:       models.IntPtr(globalSettings.Playback.RewindOnPlaybackStart),
			DisablePrequeue:             models.BoolPtr(globalSettings.Playback.DisablePrequeue),
			PrerollMode:                 globalSettings.Playback.PrerollMode,
			PrerollAssetID:              globalSettings.Playback.PrerollAssetID,
			PrerollMediaScope:           globalSettings.Playback.PrerollMediaScope,
			WatchlistAutoRemoveMovies:   globalSettings.Playback.WatchlistAutoRemoveMovies,
			WatchlistAutoRemoveShows:    globalSettings.Playback.WatchlistAutoRemoveShows,
			PrerollSkipIfPrequeueReady:  models.BoolPtr(globalSettings.Playback.PrerollSkipIfPrequeueReady),
			StreamMigrationEnabled:      models.BoolPtr(globalSettings.Playback.StreamMigrationEnabled),
			IgnoreDVCompatibilityCheck:  models.BoolPtr(globalSettings.Playback.IgnoreDVCompatibilityCheck),
			CreditsDetectionEnabled:     models.BoolPtr(globalSettings.Playback.CreditsDetectionEnabled),
			CreditsAutoSkip:             models.BoolPtr(globalSettings.Playback.CreditsAutoSkip || globalSettings.Playback.CreditsDetection),
			ScrobbleStartDelaySeconds:   models.IntPtr(globalSettings.Playback.ScrobbleStartDelaySeconds),
			MatchFrameRate:              models.BoolPtr(globalSettings.Playback.MatchFrameRate),
			LiveClosedCaptionExtraction: models.BoolPtr(globalSettings.Playback.LiveClosedCaptionExtraction),
			MaxResultsPerResolution:     models.IntPtr(globalSettings.Playback.MaxResultsPerResolution),
		},
		HomeShelves: models.HomeShelvesSettings{
			Shelves:                         shelves,
			ExploreCardPosition:             string(globalSettings.HomeShelves.ExploreCardPosition),
			ItemCap:                         globalSettings.HomeShelves.ItemCap,
			HomeShelfFocusModel:             globalSettings.HomeShelves.HomeShelfFocusModel,
			DisableTvLandscapeCardExpansion: models.BoolPtr(globalSettings.HomeShelves.DisableTvLandscapeCardExpansion),
			HomeShelfScale:                  models.FloatPtr(globalSettings.HomeShelves.HomeShelfScale),
			HomeHeroScale:                   models.FloatPtr(globalSettings.HomeShelves.HomeHeroScale),
		},
		Filtering: models.FilterSettings{
			MaxSizeMovieGB:                         models.FloatPtr(globalSettings.Filtering.MaxSizeMovieGB),
			MaxSizeEpisodeGB:                       models.FloatPtr(globalSettings.Filtering.MaxSizeEpisodeGB),
			MaxResolution:                          models.StringPtr(globalSettings.Filtering.MaxResolution),
			HDRDVPolicy:                            models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy),
			RequiredTerms:                          globalSettings.Filtering.RequiredTerms,
			FilterOutTerms:                         globalSettings.Filtering.FilterOutTerms,
			PreferredTerms:                         globalSettings.Filtering.PreferredTerms,
			NonPreferredTerms:                      globalSettings.Filtering.NonPreferredTerms,
			PreferredScraper:                       models.StringPtr(globalSettings.Filtering.PreferredScraper),
			ServicePriority:                        models.StringPtr(string(globalSettings.Filtering.ServicePriority)),
			UnknownTrackPolicy:                     string(globalSettings.Filtering.UnknownTrackPolicy),
			AdaptivePlaybackEnabled:                models.BoolPtr(globalSettings.Filtering.AdaptivePlaybackEnabled),
			AdaptiveTargetBufferFactor:             models.FloatPtr(globalSettings.Filtering.AdaptiveTargetBufferFactor),
			RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(globalSettings.Filtering.RealDebridRestrictedTermsFilterEnabled),
		},
		LiveTV: models.LiveTVSettings{
			HiddenChannels:     []string{},
			FavoriteChannels:   []string{},
			SelectedCategories: []string{},
			MaxStreams:         &maxStreams,
		},
		Display: models.DisplaySettings{
			BadgeVisibility:                              globalSettings.Display.BadgeVisibility,
			NavigationTabVisibility:                      globalSettings.Display.NavigationTabVisibility,
			WatchStateIconStyle:                          globalSettings.Display.WatchStateIconStyle,
			IncludeUnreleasedMoviesInLists:               models.BoolPtr(globalSettings.Display.IncludeUnreleasedMoviesInLists),
			IncludeUnreleasedShowsInLists:                models.BoolPtr(globalSettings.Display.IncludeUnreleasedShowsInLists),
			IncludeUnreleasedMoviesInSearch:              models.BoolPtr(globalSettings.Display.IncludeUnreleasedMoviesInSearch),
			IncludeUnreleasedShowsInSearch:               models.BoolPtr(globalSettings.Display.IncludeUnreleasedShowsInSearch),
			BypassFilteringForAIOStreamsOnly:             models.BoolPtr(globalSettings.Display.BypassFilteringForAIOStreamsOnly),
			ShowStreamSourceInfo:                         models.BoolPtr(globalSettings.Display.ShowStreamSourceInfo),
			DisableMobileTopCarousel:                     models.BoolPtr(globalSettings.Display.DisableMobileTopCarousel),
			HideContinueWatchingHeroMetadata:             models.BoolPtr(globalSettings.Display.HideContinueWatchingHeroMetadata),
			MoveDetailsRatingsToMetadata:                 models.BoolPtr(globalSettings.Display.MoveDetailsRatingsToMetadata),
			HideDetailsPoster:                            models.BoolPtr(globalSettings.Display.HideDetailsPoster),
			ShowDetailsPrequeueFilename:                  models.BoolPtr(globalSettings.Display.ShowDetailsPrequeueFilename),
			ShowDetailsSelectedTracks:                    models.BoolPtr(globalSettings.Display.ShowDetailsSelectedTracks),
			HideTVDrawerRail:                             models.BoolPtr(globalSettings.Display.HideTVDrawerRail),
			SimpleMode:                                   models.BoolPtr(globalSettings.Display.SimpleMode),
			SimpleModeHomeShelves:                        models.StringSlicePtr(globalSettings.Display.SimpleModeHomeShelves),
			DisableTVHomeCardDimming:                     models.BoolPtr(globalSettings.Display.DisableTVHomeCardDimming),
			EnableAnimations:                             models.BoolPtr(globalSettings.Display.EnableAnimations),
			EnableHeroArtPanning:                         models.BoolPtr(globalSettings.Display.EnableHeroArtPanning),
			EnableHeroArtRotation:                        models.BoolPtr(globalSettings.Display.EnableHeroArtRotation),
			ShowSeriesBackdropForMissingEpisodeArt:       models.BoolPtr(globalSettings.Display.ShowSeriesBackdropForMissingEpisodeArt),
			BlurUnwatchedEpisodeThumbnails:               models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeThumbnails),
			BlurUnwatchedEpisodeThumbnailsIncludeCurrent: models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeThumbnailsIncludeCurrent),
			BlurUnwatchedEpisodeOverviews:                models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeOverviews),
			BlurUnwatchedEpisodeOverviewsIncludeCurrent:  models.BoolPtr(globalSettings.Display.BlurUnwatchedEpisodeOverviewsIncludeCurrent),
			AppLanguage:                                  globalSettings.Display.AppLanguage,
			Appearance: models.AppearanceSettings{
				FontScale:            globalSettings.Display.Appearance.FontScale,
				AccentColor:          globalSettings.Display.Appearance.AccentColor,
				TextColor:            globalSettings.Display.Appearance.TextColor,
				SecondaryTextColor:   globalSettings.Display.Appearance.SecondaryTextColor,
				BackgroundColor:      globalSettings.Display.Appearance.BackgroundColor,
				ModalBackgroundColor: globalSettings.Display.Appearance.ModalBackgroundColor,
				ButtonStyle:          globalSettings.Display.Appearance.ButtonStyle,
				ButtonRadius:         globalSettings.Display.Appearance.ButtonRadius,
				HighContrast:         globalSettings.Display.Appearance.HighContrast,
				ReduceOverlays:       globalSettings.Display.Appearance.ReduceOverlays,
			},
		},
	}

	userSettings, err := h.userSettingsService.GetWithDefaults(userID, defaults)
	if err != nil {
		http.Error(w, "Failed to load user settings", http.StatusInternalServerError)
		return
	}

	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		scopeUserLiveSettings(&userSettings, h.configManager, userID, accountID, false)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(userSettings)
}

// SaveUserSettings saves user-specific settings
func (h *AdminUIHandler) SaveUserSettings(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	if userID == "" {
		http.Error(w, "userId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, userID); !ok {
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	var settings models.UserSettings
	if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	previous, _ := h.userSettingsService.Get(userID)
	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		restoreScopedLiveSettings(&settings, previous, h.configManager, userID, accountID, false)
		if msg := h.householdStreamLimitViolation(accountID, settings.Playback.MaxConcurrentStreams); msg != "" {
			writeJSONError(w, msg, http.StatusBadRequest)
			return
		}
	}
	keepUserQualityPresets(&settings, previous)
	if err := h.userSettingsService.Update(userID, settings); err != nil {
		http.Error(w, "Failed to save user settings", http.StatusInternalServerError)
		return
	}
	if h.GuideChanged != nil && (previous == nil || liveGuideSourcesChanged(previous.LiveTV, settings.LiveTV)) {
		h.GuideChanged()
	}
	if h.calendarService != nil {
		h.calendarService.Refresh()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(settings)
}

// householdStreamLimitViolation reports why a household may not give one of its
// people this stream limit: a person's limit can't exceed the household's.
func (h *AdminUIHandler) householdStreamLimitViolation(accountID string, limit *int) string {
	if limit == nil || *limit <= 0 || h.accountsService == nil {
		return ""
	}
	account, ok := h.accountsService.Get(accountID)
	if !ok || account.MaxStreams <= 0 || *limit <= account.MaxStreams {
		return ""
	}
	return fmt.Sprintf("A person's stream limit cannot exceed the household limit (%d)", account.MaxStreams)
}

// ResetUserSettings resets user-specific settings to global defaults
func (h *AdminUIHandler) ResetUserSettings(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	if userID == "" {
		http.Error(w, "userId parameter required", http.StatusBadRequest)
		return
	}

	if h.userSettingsService == nil {
		http.Error(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	if err := h.userSettingsService.Delete(userID); err != nil {
		http.Error(w, "Failed to reset user settings", http.StatusInternalServerError)
		return
	}
	if h.calendarService != nil {
		h.calendarService.Refresh()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "User settings reset to global defaults",
	})
}

// PropagateSettings propagates settings from global to all profiles+clients, or from a profile to its clients
func (h *AdminUIHandler) PropagateSettings(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	userID := r.URL.Query().Get("userId")

	if h.userSettingsService == nil {
		writeJSONError(w, "User settings service not available", http.StatusInternalServerError)
		return
	}

	// Load global settings
	globalSettings, err := h.configManager.Load()
	if err != nil {
		writeJSONError(w, "Failed to load global settings", http.StatusInternalServerError)
		return
	}

	// Build the filtering settings from global
	globalFilterSettings := models.FilterSettings{
		MaxSizeMovieGB:                         models.FloatPtr(globalSettings.Filtering.MaxSizeMovieGB),
		MaxSizeEpisodeGB:                       models.FloatPtr(globalSettings.Filtering.MaxSizeEpisodeGB),
		MaxResolution:                          models.StringPtr(globalSettings.Filtering.MaxResolution),
		HDRDVPolicy:                            models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy),
		RequiredTerms:                          globalSettings.Filtering.RequiredTerms,
		FilterOutTerms:                         globalSettings.Filtering.FilterOutTerms,
		PreferredTerms:                         globalSettings.Filtering.PreferredTerms,
		NonPreferredTerms:                      globalSettings.Filtering.NonPreferredTerms,
		PreferredScraper:                       models.StringPtr(globalSettings.Filtering.PreferredScraper),
		ServicePriority:                        models.StringPtr(string(globalSettings.Filtering.ServicePriority)),
		UnknownTrackPolicy:                     string(globalSettings.Filtering.UnknownTrackPolicy),
		AdaptivePlaybackEnabled:                models.BoolPtr(globalSettings.Filtering.AdaptivePlaybackEnabled),
		AdaptiveTargetBufferFactor:             models.FloatPtr(globalSettings.Filtering.AdaptiveTargetBufferFactor),
		RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(globalSettings.Filtering.RealDebridRestrictedTermsFilterEnabled),
	}

	var propagatedProfiles, propagatedClients int

	if userID == "" {
		// Propagate from global to all profiles and their clients
		allUsers := h.usersService.ListAll()
		for _, user := range allUsers {
			// Get or create user settings
			existingSettings, _ := h.userSettingsService.Get(user.ID)
			var newSettings models.UserSettings
			if existingSettings != nil {
				newSettings = *existingSettings
			} else {
				// Start with defaults
				propagateShelves := convertShelves(globalSettings.HomeShelves.Shelves)
				newSettings = models.UserSettings{
					Playback: models.PlaybackSettings{
						PreferredPlayer:             globalSettings.Playback.PreferredPlayer,
						PreferredAudioLanguage:      globalSettings.Playback.PreferredAudioLanguage,
						PreferredSubtitleLanguage:   globalSettings.Playback.PreferredSubtitleLanguage,
						AllowedTrackLanguages:       models.StringSlicePtr(globalSettings.Playback.AllowedTrackLanguages),
						PreferredSubtitleMode:       globalSettings.Playback.PreferredSubtitleMode,
						PauseWhenAppInactive:        models.BoolPtr(globalSettings.Playback.PauseWhenAppInactive),
						UseLoadingScreen:            models.BoolPtr(globalSettings.Playback.UseLoadingScreen),
						SubtitleSize:                globalSettings.Playback.SubtitleSize,
						SubtitleColor:               globalSettings.Playback.SubtitleColor,
						SubtitleOpacity:             models.FloatPtr(globalSettings.Playback.SubtitleOpacity),
						SubtitleFont:                models.StringPtr(globalSettings.Playback.SubtitleFont),
						SubtitleBold:                models.BoolPtr(globalSettings.Playback.SubtitleBold),
						SubtitleOutlineEnabled:      models.BoolPtr(globalSettings.Playback.SubtitleOutlineEnabled),
						SubtitleOutlineColor:        globalSettings.Playback.SubtitleOutlineColor,
						SubtitleOutlineWeight:       models.FloatPtr(globalSettings.Playback.SubtitleOutlineWeight),
						SubtitleBackgroundEnabled:   models.BoolPtr(globalSettings.Playback.SubtitleBackgroundEnabled),
						SubtitleBackgroundColor:     globalSettings.Playback.SubtitleBackgroundColor,
						SubtitleBackgroundOpacity:   models.FloatPtr(globalSettings.Playback.SubtitleBackgroundOpacity),
						SeekForwardSeconds:          globalSettings.Playback.SeekForwardSeconds,
						SeekBackwardSeconds:         globalSettings.Playback.SeekBackwardSeconds,
						ForceAACTranscoding:         models.BoolPtr(globalSettings.Playback.ForceAACTranscoding),
						AutoPlayTrailersTV:          models.BoolPtr(globalSettings.Playback.AutoPlayTrailersTV),
						RewindOnResumeFromPause:     models.IntPtr(globalSettings.Playback.RewindOnResumeFromPause),
						RewindOnPlaybackStart:       models.IntPtr(globalSettings.Playback.RewindOnPlaybackStart),
						DisablePrequeue:             models.BoolPtr(globalSettings.Playback.DisablePrequeue),
						PrerollMode:                 globalSettings.Playback.PrerollMode,
						PrerollAssetID:              globalSettings.Playback.PrerollAssetID,
						PrerollMediaScope:           globalSettings.Playback.PrerollMediaScope,
						WatchlistAutoRemoveMovies:   globalSettings.Playback.WatchlistAutoRemoveMovies,
						WatchlistAutoRemoveShows:    globalSettings.Playback.WatchlistAutoRemoveShows,
						PrerollSkipIfPrequeueReady:  models.BoolPtr(globalSettings.Playback.PrerollSkipIfPrequeueReady),
						StreamMigrationEnabled:      models.BoolPtr(globalSettings.Playback.StreamMigrationEnabled),
						IgnoreDVCompatibilityCheck:  models.BoolPtr(globalSettings.Playback.IgnoreDVCompatibilityCheck),
						CreditsDetectionEnabled:     models.BoolPtr(globalSettings.Playback.CreditsDetectionEnabled),
						CreditsAutoSkip:             models.BoolPtr(globalSettings.Playback.CreditsAutoSkip || globalSettings.Playback.CreditsDetection),
						ScrobbleStartDelaySeconds:   models.IntPtr(globalSettings.Playback.ScrobbleStartDelaySeconds),
						MatchFrameRate:              models.BoolPtr(globalSettings.Playback.MatchFrameRate),
						LiveClosedCaptionExtraction: models.BoolPtr(globalSettings.Playback.LiveClosedCaptionExtraction),
						MaxResultsPerResolution:     models.IntPtr(globalSettings.Playback.MaxResultsPerResolution),
					},
					HomeShelves: models.HomeShelvesSettings{
						Shelves:                         propagateShelves,
						ExploreCardPosition:             string(globalSettings.HomeShelves.ExploreCardPosition),
						ItemCap:                         globalSettings.HomeShelves.ItemCap,
						HomeShelfFocusModel:             globalSettings.HomeShelves.HomeShelfFocusModel,
						DisableTvLandscapeCardExpansion: models.BoolPtr(globalSettings.HomeShelves.DisableTvLandscapeCardExpansion),
						HomeShelfScale:                  models.FloatPtr(globalSettings.HomeShelves.HomeShelfScale),
						HomeHeroScale:                   models.FloatPtr(globalSettings.HomeShelves.HomeHeroScale),
					},
				}
			}
			// Override filtering with global settings
			newSettings.Filtering = globalFilterSettings
			if err := h.userSettingsService.Update(user.ID, newSettings); err != nil {
				writeJSONError(w, "Failed to update user "+user.ID+": "+err.Error(), http.StatusInternalServerError)
				return
			}
			propagatedProfiles++

			// Also propagate to this user's clients
			if h.clientsService != nil && h.clientSettingsService != nil {
				clients := h.clientsService.ListByUser(user.ID)
				for _, client := range clients {
					// Delete person×device overrides so they inherit from profile
					_ = h.clientSettingsService.Delete(client.ID, user.ID)
					propagatedClients++
				}
			}
		}
	} else {
		// Propagate from profile to its clients only
		// Get the profile's effective settings
		profileSettings, err := h.userSettingsService.Get(userID)
		if err != nil {
			writeJSONError(w, "Failed to get profile settings: "+err.Error(), http.StatusInternalServerError)
			return
		}

		// If profile has no overrides, use global filtering settings
		filterSettingsToPropagate := globalFilterSettings
		if profileSettings != nil {
			filterSettingsToPropagate = profileSettings.Filtering
		}

		if h.clientsService != nil && h.clientSettingsService != nil {
			clients := h.clientsService.ListByUser(userID)
			for _, client := range clients {
				// Delete person×device overrides so they inherit from profile
				_ = h.clientSettingsService.Delete(client.ID, userID)
				propagatedClients++
			}
			// If we want to explicitly set settings on clients instead of just deleting overrides:
			// We delete them so they inherit, which is cleaner
			_ = filterSettingsToPropagate // Used for logging/future enhancement
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":            true,
		"propagatedProfiles": propagatedProfiles,
		"propagatedClients":  propagatedClients,
		"message":            fmt.Sprintf("Settings propagated to %d profiles and %d clients", propagatedProfiles, propagatedClients),
	})
}

// LoginPageData holds data for the login template
type LoginPageData struct {
	Error                 string
	RequirePasswordChange bool
	ServerBasePath        string
}

// IsAuthenticated checks if the request has a valid session (any account)
func (h *AdminUIHandler) IsAuthenticated(r *http.Request) bool {
	if h.sessionsService == nil {
		return false
	}

	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil {
		return false
	}

	_, err = h.sessionsService.Validate(cookie.Value)
	return err == nil
}

// IsMasterAuthenticated checks if the request has a valid master (admin) session
func (h *AdminUIHandler) IsMasterAuthenticated(r *http.Request) bool {
	if h.sessionsService == nil {
		return false
	}

	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil {
		return false
	}

	session, err := h.sessionsService.Validate(cookie.Value)
	if err != nil {
		return false
	}

	return session.IsMaster
}

// getSession retrieves the session from the request cookie
func (h *AdminUIHandler) getSession(r *http.Request) *models.Session {
	if h.sessionsService == nil {
		return nil
	}

	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil {
		return nil
	}

	session, err := h.sessionsService.Validate(cookie.Value)
	if err != nil {
		return nil
	}

	return &session
}

func (h *AdminUIHandler) shouldGateOnboarding(r *http.Request, session *models.Session) bool {
	if session == nil || !session.IsMaster || r.Method != http.MethodGet {
		return false
	}

	path := r.URL.Path
	if h.serverBasePath != "" {
		path = strings.TrimPrefix(path, h.serverBasePath)
		if path == "" {
			path = "/"
		}
	}

	if !strings.HasPrefix(path, "/admin") {
		return false
	}
	if path == "/admin/onboarding" || strings.HasPrefix(path, "/admin/api/") || path == "/admin/login" || path == "/admin/logout" {
		return false
	}

	status, err := h.buildOnboardingStatus()
	if err != nil {
		log.Printf("[admin] failed to evaluate onboarding gate: %v", err)
		return false
	}
	return status.NeedsOnboarding
}

// getPageRoleInfo returns IsAdmin, AccountID, BasePath, and Username based on session and request path
func (h *AdminUIHandler) getPageRoleInfo(r *http.Request) (isAdmin bool, accountID string, basePath string, username string) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		return false, "", h.serverBasePath + "/admin", ""
	}

	isAdmin = session.IsMaster
	accountID = session.AccountID

	// Get username from account
	if h.accountsService != nil {
		if account, ok := h.accountsService.Get(accountID); ok {
			username = account.Username
		}
	}

	// Determine base path from request URL, prepending server base path
	if strings.HasPrefix(r.URL.Path, "/account") {
		basePath = h.serverBasePath + "/account"
	} else {
		basePath = h.serverBasePath + "/admin"
	}

	return isAdmin, accountID, basePath, username
}

// getScopedUsers returns users scoped to the account (all users for admin, filtered for regular accounts)
func (h *AdminUIHandler) getScopedUsers(isAdmin bool, accountID string) []models.User {
	if h.usersService == nil {
		return nil
	}

	if isAdmin {
		return h.usersService.List()
	}

	// For non-admin, filter to only their profiles
	allUsers := h.usersService.List()
	var scopedUsers []models.User
	for _, u := range allUsers {
		if u.AccountID == accountID {
			scopedUsers = append(scopedUsers, u)
		}
	}
	return scopedUsers
}

// profileBelongsToAccount checks if a profile belongs to the given account
func (h *AdminUIHandler) profileBelongsToAccount(profileID, accountID string) bool {
	if h.usersService == nil {
		return false
	}
	return h.usersService.BelongsToAccount(profileID, accountID)
}

func (h *AdminUIHandler) canAccessOwnedIntegration(r *http.Request, ownerAccountID string, linkedUsers []models.User) bool {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if isAdmin || accountID == "" {
		return true
	}
	if ownerAccountID != "" {
		return ownerAccountID == accountID
	}
	// Preserve access to legacy integrations created before ownership metadata
	// existed when they are already linked to one of this account's profiles.
	linkedToAccount := false
	for _, user := range linkedUsers {
		if user.AccountID != accountID {
			return false
		}
		linkedToAccount = true
	}
	return linkedToAccount
}

func (h *AdminUIHandler) requireAdminScope(w http.ResponseWriter, r *http.Request) bool {
	isAdmin, _, _, _ := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return false
	}
	return true
}

func (h *AdminUIHandler) requireProfileScope(w http.ResponseWriter, r *http.Request, profileID string) (bool, string) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if isAdmin {
		return true, accountID
	}
	if !h.profileBelongsToAccount(profileID, accountID) {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return false, accountID
	}
	return true, accountID
}

// RequireAuth is middleware that allows any authenticated account and passes session to context
func (h *AdminUIHandler) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	owned := profileaccess.Middleware(h.profileBelongsToAccount)(http.HandlerFunc(next))
	return func(w http.ResponseWriter, r *http.Request) {
		session := h.getSession(r)
		if session == nil {
			http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
			return
		}
		if session.Scope != "" {
			http.Error(w, "session not permitted for this endpoint", http.StatusForbidden)
			return
		}
		if h.shouldGateOnboarding(r, session) {
			http.Redirect(w, r, h.serverBasePath+"/admin/onboarding", http.StatusSeeOther)
			return
		}
		// Add session to context for handlers to use
		ctx := context.WithValue(r.Context(), adminSessionContextKey{}, session)
		// Also set auth context keys so shared handlers (e.g., usersHandler) can access account info
		ctx = context.WithValue(ctx, auth.ContextKeyAccountID, session.AccountID)
		ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, session.IsMaster)
		ctx = context.WithValue(ctx, auth.ContextKeySession, *session)
		owned.ServeHTTP(w, r.WithContext(ctx))
	}
}

// CaptureDebugLog accepts browser debug logs through the admin/account session-auth routes.
func (h *AdminUIHandler) CaptureDebugLog(w http.ResponseWriter, r *http.Request) {
	NewDebugHandler(log.Default()).Capture(w, r)
}

// RequireMasterAuth is middleware that only allows master (admin) accounts
func (h *AdminUIHandler) RequireMasterAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session := h.getSession(r)
		// Scoped sessions (share links) carry the creator's IsMaster flag but
		// must never unlock master-only admin routes.
		if session == nil || !session.IsMaster || session.Scope != "" {
			http.Error(w, "Admin access required", http.StatusForbidden)
			return
		}
		ctx := context.WithValue(r.Context(), adminSessionContextKey{}, session)
		// Also set auth context keys so shared handlers can access account info
		ctx = context.WithValue(ctx, auth.ContextKeyAccountID, session.AccountID)
		ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, session.IsMaster)
		next(w, r.WithContext(ctx))
	}
}

// LoginPage serves the login page (GET)
func (h *AdminUIHandler) LoginPage(w http.ResponseWriter, r *http.Request) {
	// If already authenticated, redirect to dashboard
	if h.IsAuthenticated(r) {
		http.Redirect(w, r, h.serverBasePath+"/admin", http.StatusSeeOther)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	requirePasswordChange := h.accountsService != nil && h.accountsService.HasDefaultPassword()
	if err := h.loginTemplate.ExecuteTemplate(w, "login", LoginPageData{
		RequirePasswordChange: requirePasswordChange,
		ServerBasePath:        h.serverBasePath,
	}); err != nil {
		fmt.Printf("Login template error: %v\n", err)
		http.Error(w, "Template error", http.StatusInternalServerError)
	}
}

// RegisterPageData holds data for the registration page
type RegisterPageData struct {
	Token             string
	Error             string
	ConnectionCode    string
	HasConnectionCode bool
	ServerBasePath    string
}

// RegisterPage serves the registration page (GET)
func (h *AdminUIHandler) RegisterPage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	// Validate the token if provided
	var validationError string
	var connectionCode string
	if token != "" && h.invitationsService != nil {
		if err := h.invitationsService.Validate(token); err != nil {
			validationError = err.Error()
		} else if inv, err := h.invitationsService.GetByToken(token); err == nil {
			connectionCode = inv.ConnectionCode
		}
	} else if token == "" {
		validationError = "No invitation token provided"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.registerTemplate == nil {
		http.Error(w, "Registration page not available", http.StatusInternalServerError)
		return
	}
	if err := h.registerTemplate.ExecuteTemplate(w, "register", RegisterPageData{
		Token:             token,
		Error:             validationError,
		ConnectionCode:    connectionCode,
		HasConnectionCode: strings.TrimSpace(connectionCode) != "",
		ServerBasePath:    h.serverBasePath,
	}); err != nil {
		fmt.Printf("Register template error: %v\n", err)
		http.Error(w, "Template error", http.StatusInternalServerError)
	}
}

// LoginSubmit handles login form submission (POST)
func (h *AdminUIHandler) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil || h.sessionsService == nil {
		h.renderLoginError(w, "Authentication services not configured")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.renderLoginError(w, "Invalid request")
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	newPassword := r.FormValue("new_password")
	confirmPassword := r.FormValue("confirm_password")

	if username == "" {
		h.renderLoginError(w, "Username is required")
		return
	}
	if password == "" {
		h.renderLoginError(w, "Password is required")
		return
	}

	// Authenticate using accounts service
	account, err := h.accountsService.Authenticate(username, password)
	if err != nil {
		if errors.Is(err, accounts.ErrAccountExpired) {
			h.renderLoginError(w, "This account has expired")
		} else {
			h.renderLoginError(w, "Invalid username or password")
		}
		return
	}
	if account.IsMaster && h.accountsService.HasDefaultPassword() {
		// Replace the shared bootstrap credential before creating a session.
		// This works through Docker bridges without treating bridge networks as
		// trusted localhost peers.
		if strings.TrimSpace(newPassword) == "" {
			h.renderLoginError(w, "Choose a new admin password to finish initial setup")
			return
		}
		if newPassword != confirmPassword {
			h.renderLoginError(w, "New passwords do not match")
			return
		}
		if err := h.accountsService.ReplaceDefaultMasterPassword(newPassword); err != nil {
			if errors.Is(err, accounts.ErrPasswordRequired) || strings.TrimSpace(newPassword) == accounts.DefaultMasterPassword {
				h.renderLoginError(w, "The new password must be different from the default password")
			} else {
				h.renderLoginError(w, "The default password was already changed; sign in again")
			}
			return
		}
	}

	// Check if "remember me" is checked
	rememberMe := r.FormValue("remember") == "1"
	sessionDuration := adminSessionDuration
	if rememberMe {
		sessionDuration = adminSessionDurationRememberMe
	}

	// Create session with appropriate duration
	userAgent := r.Header.Get("User-Agent")
	ipAddress := getClientIPAddress(r)
	session, err := h.sessionsService.CreateWithDuration(account.ID, account.IsMaster, userAgent, ipAddress, sessionDuration)
	if err != nil {
		h.renderLoginError(w, "Failed to create session")
		return
	}

	maxAge := int(sessionDuration.Seconds())

	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    session.Token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   requestsecurity.IsSecure(r),
		SameSite: http.SameSiteLaxMode,
	})

	// Redirect based on account type
	if account.IsMaster {
		http.Redirect(w, r, h.serverBasePath+"/admin", http.StatusSeeOther)
	} else {
		http.Redirect(w, r, h.serverBasePath+"/account", http.StatusSeeOther)
	}
}

// Logout handles logout requests
func (h *AdminUIHandler) Logout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(adminSessionCookieName)
	if err == nil && h.sessionsService != nil {
		h.sessionsService.Revoke(cookie.Value)
	}

	// Clear the cookie
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	http.Redirect(w, r, h.serverBasePath+"/admin/login", http.StatusSeeOther)
}

func (h *AdminUIHandler) renderLoginError(w http.ResponseWriter, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	requirePasswordChange := h.accountsService != nil && h.accountsService.HasDefaultPassword()
	if err := h.loginTemplate.ExecuteTemplate(w, "login", LoginPageData{
		Error:                 errMsg,
		RequirePasswordChange: requirePasswordChange,
		ServerBasePath:        h.serverBasePath,
	}); err != nil {
		fmt.Printf("Login template error: %v\n", err)
		http.Error(w, "Template error", http.StatusInternalServerError)
	}
}

// TestIndexerRequest represents a request to test an indexer
type TestIndexerRequest struct {
	URL          string `json:"url"`
	APIKey       string `json:"apiKey"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	UserAgent    string `json:"userAgent"`
	StealthProxy bool   `json:"stealthProxy"`
}

// TestIndexer tests an indexer by running a search
func (h *AdminUIHandler) TestIndexer(w http.ResponseWriter, r *http.Request) {
	var req TestIndexerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.URL == "" {
		http.Error(w, "URL is required", http.StatusBadRequest)
		return
	}

	if strings.EqualFold(strings.TrimSpace(req.Type), "prowlarr") && !isProwlarrPerIndexerURL(req.URL) {
		indexers, err := fetchProwlarrIndexers(r.Context(), req.URL, req.APIKey)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Prowlarr discovery failed: %v", err),
			})
			return
		}
		count := countProwlarrIndexers(indexers, "usenet")
		if count == 0 {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Prowlarr is reachable, but no enabled usenet indexers with search support were found",
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Prowlarr is reachable and %d usenet indexer(s) can be added on save", count),
		})
		return
	}

	// Build the test URL
	testURL := strings.TrimRight(strings.TrimSpace(req.URL), "/")
	if !strings.HasSuffix(strings.ToLower(testURL), "/api") {
		testURL = strings.TrimRight(testURL, "/") + "/api"
	}

	// Make a test search request
	client := &http.Client{Timeout: 15 * time.Second}
	searchURL := fmt.Sprintf("%s?t=search&q=test&apikey=%s", testURL, url.QueryEscape(req.APIKey))

	searchReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, searchURL, nil)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	httpheaders.SetIndexerSearchHeaders(searchReq, req.UserAgent)
	// Mirror the live search path: if stealth routing is on for this indexer,
	// run the test through the proxy too, so an indexer that only accepts the
	// proxy's client profile is not reported as unreachable.
	if req.StealthProxy {
		// Resolve the endpoint fail-closed: fall back to the managed default when
		// settings cannot be read, so an opted-in indexer is never tested over a
		// direct (unproxied) connection.
		proxy := stealthproxy.DefaultEndpoint()
		if h.configManager != nil {
			if settings, err := h.configManager.Load(); err == nil {
				proxy = settings.EffectiveStealthProxyURL()
			}
		}
		if err := stealthproxy.Rewrite(searchReq, proxy); err != nil {
			// Fail closed, like the live search path: report the failure instead
			// of testing a direct (unproxied) connection.
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Stealth proxy required but request could not be routed: %v", err),
			})
			return
		}
	}
	resp, err := apiusage.Do(client, displayName(req.Name, "Indexer"), "Indexer search test", searchReq)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		message := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(string(body)), "cloudflare") {
			message = "HTTP 403: Cloudflare blocked the indexer request. Check that the indexer URL is its Newznab base/API URL (not a login page). If it is correct, contact the indexer about access from your backend server's IP address."
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   message,
		})
		return
	}

	// newznab/torznab indexers report failures (bad API key, exhausted request
	// limit, etc.) with a 200 status and an <error> body. Surface those as a
	// failed test instead of a misleading "reachable and responding".
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Failed to read indexer response: " + err.Error()})
		return
	}
	if msg, isErr := parseNewznabError(body); isErr {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   msg,
		})
		return
	}
	if _, err := parseNewznabFeed(body); err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Indexer is reachable and responding",
	})
}

type SearchDiagnosticsRequest struct {
	Query     string `json:"query"`
	MediaType string `json:"mediaType"`
	IMDBID    string `json:"imdbId"`
	Year      int    `json:"year"`
}

type SearchDiagnosticSourceResult struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Group      string `json:"group"`
	Success    bool   `json:"success"`
	Count      int    `json:"count"`
	DurationMS int64  `json:"durationMs"`
	Error      string `json:"error,omitempty"`
}

type SearchDiagnosticsResponse struct {
	Query             string                         `json:"query"`
	MediaType         string                         `json:"mediaType"`
	TotalResults      int                            `json:"totalResults"`
	DurationMS        int64                          `json:"durationMs"`
	TimeoutSec        float64                        `json:"timeoutSec"`
	DiagnosticTimeout int                            `json:"diagnosticTimeoutSec"`
	Sources           []SearchDiagnosticSourceResult `json:"sources"`
}

type diagnosticsRSSFeed struct {
	XMLName xml.Name `xml:"rss"`
	Channel *struct {
		Items []struct{} `xml:"item"`
	} `xml:"channel"`
}

func parseNewznabFeed(body []byte) (diagnosticsRSSFeed, error) {
	var feed diagnosticsRSSFeed
	if err := xml.Unmarshal(body, &feed); err != nil || feed.Channel == nil {
		return feed, fmt.Errorf("Indexer did not return a Newznab RSS feed; check that its URL points to the Newznab API endpoint")
	}
	return feed, nil
}

// parseNewznabError detects the <error> document newznab/torznab indexers
// return with HTTP 200 (bad API key, exhausted limits, ...).
func parseNewznabError(body []byte) (string, bool) {
	return indexer.ParseNewznabError(body)
}

func (h *AdminUIHandler) RunSearchDiagnostics(w http.ResponseWriter, r *http.Request) {
	var req SearchDiagnosticsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		writeJSONError(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	query := strings.TrimSpace(req.Query)
	if query == "" {
		query = "The Matrix"
	}
	mediaType := strings.ToLower(strings.TrimSpace(req.MediaType))
	if mediaType == "" {
		mediaType = "movie"
	}
	imdbID := strings.TrimSpace(req.IMDBID)
	if imdbID == "" && strings.EqualFold(query, "The Matrix") {
		imdbID = "tt0133093"
	}
	year := req.Year
	if year == 0 && strings.EqualFold(query, "The Matrix") {
		year = 1999
	}
	const diagnosticTimeoutSec = 10

	startedAt := time.Now()
	resp := SearchDiagnosticsResponse{
		Query:             query,
		MediaType:         mediaType,
		TimeoutSec:        settings.Streaming.IndexerTimeoutSec,
		DiagnosticTimeout: diagnosticTimeoutSec,
		Sources:           []SearchDiagnosticSourceResult{},
	}
	if resp.TimeoutSec <= 0 {
		resp.TimeoutSec = 5
	}

	for _, idx := range settings.Indexers {
		if !idx.Enabled {
			continue
		}
		result := h.runIndexerSearchDiagnostic(r.Context(), idx, query, diagnosticTimeoutSec)
		resp.TotalResults += result.Count
		resp.Sources = append(resp.Sources, result)
	}

	for _, scraper := range settings.TorrentScrapers {
		if !scraper.Enabled {
			continue
		}
		result := h.runScraperSearchDiagnostic(r.Context(), settings, scraper, query, mediaType, imdbID, year, diagnosticTimeoutSec)
		resp.TotalResults += result.Count
		resp.Sources = append(resp.Sources, result)
	}

	resp.DurationMS = time.Since(startedAt).Milliseconds()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (h *AdminUIHandler) GetConnectionsUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"entries":         apiusage.GetTracker().Snapshot(),
		"outboundEntries": apiusage.GetTracker().SnapshotOutbound(),
	})
}

func (h *AdminUIHandler) runIndexerSearchDiagnostic(ctx context.Context, idx config.IndexerConfig, query string, timeout float64) SearchDiagnosticSourceResult {
	startedAt := time.Now()
	result := SearchDiagnosticSourceResult{
		Name:  displayName(idx.Name, "Indexer"),
		Type:  displayName(idx.Type, "newznab"),
		Group: "usenet",
	}

	if timeout <= 0 {
		timeout = 5
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout*float64(time.Second)))
	defer cancel()

	endpoint := strings.TrimSpace(idx.URL)
	if endpoint == "" {
		result.Error = "missing URL"
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	if !strings.HasSuffix(strings.ToLower(strings.TrimRight(endpoint, "/")), "/api") {
		endpoint = strings.TrimRight(endpoint, "/") + "/api"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		result.Error = "invalid URL: " + err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	params := url.Values{}
	params.Set("apikey", idx.APIKey)
	params.Set("t", "search")
	params.Set("q", query)
	if cats := strings.TrimSpace(idx.Categories); cats != "" {
		params.Set("cat", cats)
	}
	u.RawQuery = params.Encode()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	addBrowserHeaders(httpReq)

	httpClient := &http.Client{Timeout: time.Duration(timeout * float64(time.Second))}
	httpResp, err := apiusage.Do(httpClient, displayName(idx.Name, "Indexer"), "Indexer search diagnostic", httpReq)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 512))
		result.Error = fmt.Sprintf("%s: %s", httpResp.Status, strings.TrimSpace(string(body)))
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	// A 200 response may still be a newznab/torznab API error (bad key, request
	// limit reached, etc.) rather than a feed. Treat it as a failed source so the
	// diagnostics table shows the reason instead of a healthy "0 results".
	if msg, isErr := parseNewznabError(body); isErr {
		result.Error = msg
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	feed, err := parseNewznabFeed(body)
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	result.Success = true
	result.Count = len(feed.Channel.Items)
	result.DurationMS = time.Since(startedAt).Milliseconds()
	return result
}

func (h *AdminUIHandler) runScraperSearchDiagnostic(ctx context.Context, settings config.Settings, scraper config.TorrentScraperConfig, query, mediaType, imdbID string, year int, timeout float64) SearchDiagnosticSourceResult {
	startedAt := time.Now()
	result := SearchDiagnosticSourceResult{
		Name:  displayName(scraper.Name, "Torrent Source"),
		Type:  displayName(scraper.Type, "torrentio"),
		Group: "torrent",
	}

	tmp, err := os.CreateTemp("", "strmr-search-diagnostic-*.json")
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	testSettings := settings
	testSettings.TorrentScrapers = []config.TorrentScraperConfig{scraper}
	testSettings.Streaming.IndexerTimeoutSec = timeout
	mgr := config.NewManager(tmpPath)
	if err := mgr.Save(testSettings); err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	searchSvc := debrid.NewSearchService(mgr)
	if timeout <= 0 {
		timeout = 5
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout*float64(time.Second)))
	defer cancel()

	results, err := searchSvc.Search(reqCtx, debrid.SearchOptions{
		Query:      query,
		MaxResults: 100,
		IMDBID:     imdbID,
		MediaType:  mediaType,
		Year:       year,
		SkipFilter: true,
	})
	if err != nil {
		result.Error = err.Error()
		result.DurationMS = time.Since(startedAt).Milliseconds()
		return result
	}

	result.Success = true
	result.Count = len(results)
	result.DurationMS = time.Since(startedAt).Milliseconds()
	return result
}

type SearchTimeoutRequest struct {
	TimeoutSec float64 `json:"timeoutSec"`
}

func (h *AdminUIHandler) SaveSearchTimeout(w http.ResponseWriter, r *http.Request) {
	var req SearchTimeoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.TimeoutSec < 0.1 || req.TimeoutSec > 120 {
		writeJSONError(w, "Timeout must be between 0.1 and 120 seconds", http.StatusBadRequest)
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.Streaming.IndexerTimeoutSec = req.TimeoutSec
		return nil
	}, func(err error) {
		writeJSONError(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		writeJSONError(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}
	if h.debridSearchService != nil {
		h.debridSearchService.ReloadScrapers()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":    true,
		"timeoutSec": req.TimeoutSec,
	})
}

// TestScraperRequest represents a request to test the torrentio scraper
type TestScraperRequest struct {
	Name              string            `json:"name"`
	Type              string            `json:"type"`
	URL               string            `json:"url"`
	APIKey            string            `json:"apiKey"`
	Options           string            `json:"options"` // Torrentio URL options
	SkipNameFiltering bool              `json:"skipNameFiltering"`
	Config            map[string]string `json:"config"`
}

// addBrowserHeaders adds browser-like headers to avoid being blocked
func addBrowserHeaders(req *http.Request) {
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json,text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("DNT", "1")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Cache-Control", "no-cache")
}

// TestScraper tests a torrent scraper by running a test search
func (h *AdminUIHandler) TestScraper(w http.ResponseWriter, r *http.Request) {
	var req TestScraperRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	switch strings.ToLower(req.Type) {
	case "jackett":
		h.testJackettScraper(w, req)
	case "prowlarr":
		h.testProwlarrTorrentSource(w, req)
	case "zilean":
		h.testZileanScraper(w, req)
	case "aiostreams":
		h.testAIOStreamsScraper(w, req)
	case "stremio-direct":
		h.testDirectStremioScraper(w, req)
	case "nyaa":
		h.testNyaaScraper(w, req)
	case "comet":
		h.testCometScraper(w, req)
	case "mediafusion":
		h.testMediaFusionScraper(w, req)
	case "internetarchive":
		h.testInternetArchiveScraper(w, req)
	case "torrentio":
		fallthrough
	default:
		h.testTorrentioScraper(w, req.Options, req.URL, req.SkipNameFiltering)
	}
}

func (h *AdminUIHandler) testDirectStremioScraper(w http.ResponseWriter, req TestScraperRequest) {
	if strings.TrimSpace(req.URL) == "" {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Stremio addon manifest URL is required"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	scraper := debrid.NewDirectStremioScraper(req.URL, req.Name, &http.Client{Timeout: 30 * time.Second})
	results, err := scraper.Search(ctx, debrid.SearchRequest{
		IMDBID:     "tt0133093",
		MaxResults: 3,
		Parsed: debrid.ParsedQuery{
			Title:     "The Matrix",
			MediaType: debrid.MediaTypeMovie,
		},
	})
	if err != nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": fmt.Sprintf("Direct Stremio test failed: %v", err)})
		return
	}
	if len(results) == 0 {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Direct Stremio addon returned no playable streams for the test title (The Matrix). Check the addon's manifest URL and configuration."})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success":                true,
		"message":                fmt.Sprintf("Direct Stremio source is working (%d playable streams)", len(results)),
		"count":                  len(results),
		"nameMatchingSuggestion": sourceTestNameMatchingSuggestion(results, req.SkipNameFiltering),
	})
}

func (h *AdminUIHandler) testInternetArchiveScraper(w http.ResponseWriter, req TestScraperRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	scraper := debrid.NewInternetArchiveScraper(&http.Client{Timeout: 20 * time.Second}, req.URL, req.Name, map[string]string{
		"maxItems":        "3",
		"maxFilesPerItem": "1",
	})
	results, err := scraper.Search(ctx, debrid.SearchRequest{
		Query: "Dragnet",
		Parsed: debrid.ParsedQuery{
			Title:     "Dragnet",
			MediaType: debrid.MediaTypeSeries,
		},
		MaxResults: 3,
	})
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Internet Archive search failed: %v", err),
		})
		return
	}
	if len(results) == 0 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Internet Archive search returned no playable test videos",
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":                true,
		"message":                fmt.Sprintf("Internet Archive is working (%d playable test videos found)", len(results)),
		"nameMatchingSuggestion": sourceTestNameMatchingSuggestion(results, req.SkipNameFiltering),
	})
}

// testTorrentioScraper tests torrentio by checking cinemeta and then torrentio endpoints
func (h *AdminUIHandler) testTorrentioScraper(w http.ResponseWriter, options, customURL string, skipNameFiltering bool) {
	client := &http.Client{Timeout: 15 * time.Second}

	// First test cinemeta (used by torrentio)
	cinemetaURL := "https://v3-cinemeta.strem.io/catalog/movie/search=test.json"
	cinemetaReq, err := http.NewRequest(http.MethodGet, cinemetaURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(cinemetaReq)

	resp, err := apiusage.Do(client, "Cinemeta", "Torrentio metadata search", cinemetaReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Cinemeta connection failed: %v", err),
		})
		return
	}
	resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Cinemeta returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Test torrentio with a known IMDB ID (The Matrix)
	// Include options in URL if provided, use custom URL if set
	baseURL := "https://torrentio.strem.fun"
	if u := strings.TrimRight(strings.TrimSpace(customURL), "/"); u != "" {
		baseURL = u
	}
	var torrentioURL string
	options = strings.TrimSpace(options)
	if options != "" {
		torrentioURL = fmt.Sprintf("%s/%s/stream/movie/tt0133093.json", baseURL, options)
	} else {
		torrentioURL = fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL)
	}
	torrentioReq, err := http.NewRequest(http.MethodGet, torrentioURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(torrentioReq)

	resp, err = apiusage.Do(client, "Torrentio", "Stream search", torrentioReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Torrentio connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Torrentio returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Parse response to count streams
	var result struct {
		Streams []sourceTestStream `json:"streams"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Torrentio did not return a Stremio stream response (%v). Check the Torrentio URL/options.", err),
		})
		return
	}

	json.NewEncoder(w).Encode(addonStreamTestResponse("Torrentio", "torrentio", "", result.Streams, skipNameFiltering))
}

// testJackettScraper tests Jackett by fetching capabilities
func (h *AdminUIHandler) testJackettScraper(w http.ResponseWriter, req TestScraperRequest) {
	if req.URL == "" || req.APIKey == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Jackett URL and API key are required",
		})
		return
	}

	client := &http.Client{Timeout: 15 * time.Second}
	baseURL := strings.TrimRight(req.URL, "/")

	// Test by fetching capabilities
	capsURL := fmt.Sprintf("%s/api/v2.0/indexers/all/results/torznab/api?apikey=%s&t=caps", baseURL, req.APIKey)
	capsReq, err := http.NewRequest(http.MethodGet, capsURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}

	resp, err := apiusage.Do(client, "Jackett", "Capabilities", capsReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Jackett connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Invalid API key",
		})
		return
	}

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Jackett returned HTTP %d", resp.StatusCode),
		})
		return
	}
	if capsBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err == nil {
		if msg, isErr := parseNewznabError(capsBody); isErr {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Jackett returned an error: " + msg,
			})
			return
		}
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Jackett is working", req,
		debrid.NewJackettScraper(req.URL, req.APIKey, req.Name, client)))
}

func (h *AdminUIHandler) testProwlarrTorrentSource(w http.ResponseWriter, req TestScraperRequest) {
	if strings.TrimSpace(req.URL) == "" || strings.TrimSpace(req.APIKey) == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Prowlarr URL and API key are required",
		})
		return
	}

	if !isProwlarrPerIndexerURL(req.URL) {
		indexers, err := fetchProwlarrIndexers(context.Background(), req.URL, req.APIKey)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Prowlarr discovery failed: %v", err),
			})
			return
		}
		count := countProwlarrIndexers(indexers, "torrent")
		if count == 0 {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Prowlarr is reachable, but no enabled torrent indexers with search support were found",
			})
			return
		}
		var scrapers []debrid.Scraper
		for _, idx := range indexers {
			if shouldUseProwlarrIndexer(idx, "torrent") {
				scrapers = append(scrapers, debrid.NewProwlarrScraper(joinProwlarrIndexerURL(req.URL, idx.ID), req.APIKey, req.Name, &http.Client{Timeout: 10 * time.Second}))
			}
		}
		json.NewEncoder(w).Encode(sourceTestSearchResponse(fmt.Sprintf("Prowlarr is reachable and %d torrent indexer(s) can be added on save", count), req, scrapers...))
		return
	}

	scraper := debrid.NewProwlarrScraper(req.URL, req.APIKey, req.Name, &http.Client{Timeout: 15 * time.Second})
	if err := scraper.TestConnection(context.Background()); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Prowlarr connection failed: %v", err),
		})
		return
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Prowlarr torrent source is working", req, scraper))
}

func countProwlarrIndexers(indexers []prowlarrIndexerInfo, protocol string) int {
	count := 0
	for _, idx := range indexers {
		if shouldUseProwlarrIndexer(idx, protocol) {
			count++
		}
	}
	return count
}

// testZileanScraper tests a Zilean instance by querying its DMM filtered API
func (h *AdminUIHandler) testZileanScraper(w http.ResponseWriter, req TestScraperRequest) {
	if req.URL == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Zilean URL is required",
		})
		return
	}

	client := &http.Client{Timeout: 15 * time.Second}
	baseURL := strings.TrimRight(req.URL, "/")

	// Test by making a simple query to the DMM filtered endpoint
	testURL := fmt.Sprintf("%s/dmm/filtered?Query=test", baseURL)
	testReq, err := http.NewRequest(http.MethodGet, testURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	testReq.Header.Set("Accept", "application/json")

	resp, err := apiusage.Do(client, "Zilean", "Search test", testReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Zilean connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Zilean returned HTTP %d", resp.StatusCode),
		})
		return
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Zilean is working", req,
		debrid.NewZileanScraper(req.URL, req.Name, client)))
}

// testAIOStreamsScraper tests an AIOStreams instance by fetching its manifest and a test stream
func (h *AdminUIHandler) testAIOStreamsScraper(w http.ResponseWriter, req TestScraperRequest) {
	if req.URL == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "AIOStreams URL is required (full URL including config token)",
		})
		return
	}

	client := &http.Client{Timeout: 30 * time.Second}
	baseURL := strings.TrimRight(req.URL, "/")
	// Strip /manifest.json if user included it
	baseURL = strings.TrimSuffix(baseURL, "/manifest.json")

	// Test by fetching the manifest
	manifestURL := fmt.Sprintf("%s/manifest.json", baseURL)
	manifestReq, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(manifestReq)

	resp, err := apiusage.Do(client, "AIOStreams", "Manifest", manifestReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("AIOStreams connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("AIOStreams returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Try to parse manifest to get addon name
	var manifest struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "AIOStreams responded, but not with a Stremio manifest. " + aioManifestURLHint,
		})
		return
	}
	aioLabel := fmt.Sprintf("AIOStreams (%s v%s)", manifest.Name, manifest.Version)

	// Test a stream query (The Matrix - a known IMDB ID). A misconfigured
	// AIOStreams URL still serves a manifest, so only the stream response
	// proves the source works.
	streamURL := fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL)
	streamReq, err := http.NewRequest(http.MethodGet, streamURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, err.Error()))
		return
	}
	addBrowserHeaders(streamReq)

	streamResp, err := apiusage.Do(client, "AIOStreams", "Stream search", streamReq)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, err.Error()))
		return
	}
	defer streamResp.Body.Close()

	if streamResp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, fmt.Sprintf("HTTP %d", streamResp.StatusCode)))
		return
	}

	var streamResult struct {
		Streams []sourceTestStream `json:"streams"`
	}
	if err := json.NewDecoder(streamResp.Body).Decode(&streamResult); err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(aioLabel, aioManifestURLHint, "response was not a Stremio stream list"))
		return
	}

	json.NewEncoder(w).Encode(addonStreamTestResponse(aioLabel, "aiostreams", aioManifestURLHint, streamResult.Streams, req.SkipNameFiltering))
}

// aioManifestURLHint points at the most common AIOStreams misconfiguration:
// entering the server address instead of the configured manifest URL.
const aioManifestURLHint = "Use the full configured manifest URL from AIOStreams (…/stremio/<uuid>/<config>/manifest.json), not just the server address."

// testNyaaScraper tests Nyaa by querying its RSS feed
func (h *AdminUIHandler) testNyaaScraper(w http.ResponseWriter, req TestScraperRequest) {
	client := &http.Client{Timeout: 15 * time.Second}

	// Test by making a simple RSS query to Nyaa
	baseURL := strings.TrimRight(strings.TrimSpace(req.URL), "/")
	if baseURL == "" {
		baseURL = "https://nyaa.si"
	}
	testURL := baseURL + "/?page=rss&f=0&c=1_0&q=test"
	testReq, err := http.NewRequest(http.MethodGet, testURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	testReq.Header.Set("Accept", "application/rss+xml, application/xml, text/xml")
	testReq.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mediastorm/1.0)")

	resp, err := apiusage.Do(client, "Nyaa", "RSS search", testReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Nyaa connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Nyaa returned HTTP %d", resp.StatusCode),
		})
		return
	}

	json.NewEncoder(w).Encode(sourceTestSearchResponse("Nyaa is reachable", req,
		debrid.NewNyaaScraper(baseURL, req.Name, req.Config["category"], req.Config["filter"], client)))
}

// testCometScraper tests a Comet instance by fetching its manifest and a test stream
func (h *AdminUIHandler) testCometScraper(w http.ResponseWriter, req TestScraperRequest) {
	client := &http.Client{Timeout: 15 * time.Second}

	// Determine base URL
	baseURL := strings.TrimSpace(req.URL)
	if baseURL == "" {
		baseURL = "https://comet.elfhosted.com"
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	baseURL = strings.TrimSuffix(baseURL, "/manifest.json")

	// Build manifest URL with options if present
	options := strings.TrimSpace(req.Options)
	var manifestURL string
	if options != "" {
		manifestURL = fmt.Sprintf("%s/%s/manifest.json", baseURL, options)
	} else {
		manifestURL = fmt.Sprintf("%s/manifest.json", baseURL)
	}

	// Test by fetching manifest
	manifestReq, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(manifestReq)

	resp, err := apiusage.Do(client, "Comet", "Manifest", manifestReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Comet connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Comet returned HTTP %d", resp.StatusCode),
		})
		return
	}

	// Parse manifest to verify it's a valid Stremio addon
	var manifest struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to parse manifest: %v", err),
		})
		return
	}

	// Try to fetch a test stream (The Matrix - tt0133093)
	var streamURL string
	if options != "" {
		streamURL = fmt.Sprintf("%s/%s/stream/movie/tt0133093.json", baseURL, options)
	} else {
		streamURL = fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL)
	}

	cometLabel := fmt.Sprintf("Comet (%s v%s)", manifest.Name, manifest.Version)
	const cometHint = "Check the Comet configuration string (options) and its debrid settings."
	streamReq, err := http.NewRequest(http.MethodGet, streamURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, err.Error()))
		return
	}
	addBrowserHeaders(streamReq)

	streamResp, err := apiusage.Do(client, "Comet", "Stream search", streamReq)
	if err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, err.Error()))
		return
	}
	defer streamResp.Body.Close()

	if streamResp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, fmt.Sprintf("HTTP %d", streamResp.StatusCode)))
		return
	}

	var streamResult struct {
		Streams []sourceTestStream `json:"streams"`
	}
	if err := json.NewDecoder(streamResp.Body).Decode(&streamResult); err != nil {
		json.NewEncoder(w).Encode(addonStreamRequestFailure(cometLabel, cometHint, "response was not a Stremio stream list"))
		return
	}

	json.NewEncoder(w).Encode(addonStreamTestResponse(cometLabel, "comet", cometHint, streamResult.Streams, req.SkipNameFiltering))
}

// testMediaFusionScraper tests a MediaFusion instance by fetching its manifest and a test playback/stream endpoint.
func (h *AdminUIHandler) testMediaFusionScraper(w http.ResponseWriter, req TestScraperRequest) {
	client := &http.Client{Timeout: 20 * time.Second}

	baseURL := strings.TrimSpace(req.URL)
	if baseURL == "" {
		baseURL = "https://mediafusion.elfhosted.com"
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	baseURL = strings.TrimSuffix(baseURL, "/manifest.json")

	manifestURL := fmt.Sprintf("%s/manifest.json", baseURL)
	manifestReq, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to create request: %v", err),
		})
		return
	}
	addBrowserHeaders(manifestReq)

	resp, err := apiusage.Do(client, "MediaFusion", "Manifest", manifestReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("MediaFusion connection failed: %v", err),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("MediaFusion returned HTTP %d", resp.StatusCode),
		})
		return
	}

	var manifest struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to parse manifest: %v", err),
		})
		return
	}

	testEndpoints := []string{
		fmt.Sprintf("%s/playback/movie/tt0133093.json", baseURL),
		fmt.Sprintf("%s/stream/movie/tt0133093.json", baseURL),
	}

	mfLabel := fmt.Sprintf("MediaFusion (%s v%s)", manifest.Name, manifest.Version)
	const mfHint = "Check that the URL is your configured MediaFusion manifest URL and its debrid settings."
	lastFailure := "no test endpoint responded"
	for _, streamURL := range testEndpoints {
		streamReq, err := http.NewRequest(http.MethodGet, streamURL, nil)
		if err != nil {
			lastFailure = err.Error()
			continue
		}
		addBrowserHeaders(streamReq)

		streamResp, err := apiusage.Do(client, "MediaFusion", "Stream search", streamReq)
		if err != nil {
			lastFailure = err.Error()
			continue
		}
		if streamResp.StatusCode >= 400 {
			streamResp.Body.Close()
			lastFailure = fmt.Sprintf("HTTP %d", streamResp.StatusCode)
			continue
		}

		var streamResult struct {
			Streams []sourceTestStream `json:"streams"`
		}
		err = json.NewDecoder(streamResp.Body).Decode(&streamResult)
		streamResp.Body.Close()
		if err != nil {
			lastFailure = "response was not a Stremio stream list"
			continue
		}

		json.NewEncoder(w).Encode(addonStreamTestResponse(mfLabel, "mediafusion", mfHint, streamResult.Streams, req.SkipNameFiltering))
		return
	}

	json.NewEncoder(w).Encode(addonStreamRequestFailure(mfLabel, mfHint, lastFailure))
}

// TestUsenetProviderRequest represents a request to test a usenet provider
type TestUsenetProviderRequest struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	SSL      bool   `json:"ssl"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// TestUsenetEngineRequest represents a request to test an external usenet engine.
type TestUsenetEngineRequest struct {
	Name           string            `json:"name"`
	Type           string            `json:"type"`
	TestMode       string            `json:"testMode"`
	ArtifactURL    string            `json:"artifactUrl"`
	BaseURL        string            `json:"baseUrl"`
	APIPath        string            `json:"apiPath"`
	APIKey         string            `json:"apiKey"`
	Username       string            `json:"username"`
	Password       string            `json:"password"`
	WebDAVBaseURL  string            `json:"webdavBaseUrl"`
	WebDAVUsername string            `json:"webdavUsername"`
	WebDAVPassword string            `json:"webdavPassword"`
	Category       string            `json:"category"`
	Priority       string            `json:"priority"`
	PollInterval   int               `json:"pollIntervalSeconds"`
	Timeout        int               `json:"timeoutSeconds"`
	Config         map[string]string `json:"config"`
}

type testUsenetEngineNZBResult struct {
	Message     string
	ArtifactURL string
}

// TestUsenetProvider tests a usenet provider by connecting to the NNTP server
func (h *AdminUIHandler) TestUsenetProvider(w http.ResponseWriter, r *http.Request) {
	var req TestUsenetProviderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Host == "" {
		http.Error(w, "Host is required", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	// Connect to the NNTP server
	addr := fmt.Sprintf("%s:%d", req.Host, req.Port)
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Connection failed: %v", err),
		})
		return
	}
	defer conn.Close()

	// Handle SSL if needed
	if req.SSL {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: req.Host})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("TLS handshake failed: %v", err),
			})
			return
		}
		conn = tlsConn
	}

	// Set deadline for reading
	conn.SetDeadline(time.Now().Add(10 * time.Second))

	// Read greeting
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to read greeting: %v", err),
		})
		return
	}

	// Check for valid NNTP greeting (200 or 201)
	if !strings.HasPrefix(line, "200") && !strings.HasPrefix(line, "201") {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Unexpected greeting: %s", strings.TrimSpace(line)),
		})
		return
	}

	// Try to authenticate if credentials provided
	if req.Username != "" {
		// Send AUTHINFO USER
		fmt.Fprintf(conn, "AUTHINFO USER %s\r\n", req.Username)
		line, err = reader.ReadString('\n')
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Auth failed: %v", err),
			})
			return
		}

		// Check if password is required (381) or auth succeeded (281)
		if strings.HasPrefix(line, "381") {
			// Send password
			fmt.Fprintf(conn, "AUTHINFO PASS %s\r\n", req.Password)
			line, err = reader.ReadString('\n')
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   fmt.Sprintf("Password auth failed: %v", err),
				})
				return
			}
		}

		if !strings.HasPrefix(line, "281") && !strings.HasPrefix(line, "200") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Authentication rejected: %s", strings.TrimSpace(line)),
			})
			return
		}
	}

	// Send QUIT
	fmt.Fprintf(conn, "QUIT\r\n")

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "NNTP connection successful, authentication passed",
	})
}

// TestUsenetEngine tests a SAB-compatible external usenet engine control API.
func (h *AdminUIHandler) TestUsenetEngine(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req TestUsenetEngineRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Invalid request body",
		})
		return
	}

	if strings.TrimSpace(req.BaseURL) == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Base URL is required",
		})
		return
	}
	if strings.TrimSpace(req.WebDAVBaseURL) == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "WebDAV Base URL is required",
		})
		return
	}

	if req.Config == nil {
		req.Config = map[string]string{}
	}

	testMode := strings.ToLower(strings.TrimSpace(req.TestMode))
	if testMode == "" {
		testMode = "full"
	}
	if testMode != "basic" && testMode != "full" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "testMode must be basic or full",
		})
		return
	}

	testTimeout := 15 * time.Second
	if testMode == "full" {
		testTimeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), testTimeout)
	defer cancel()

	engineSettings := config.UsenetEngineSettings{
		Name:                req.Name,
		Type:                req.Type,
		BaseURL:             req.BaseURL,
		APIPath:             req.APIPath,
		APIKey:              req.APIKey,
		Username:            req.Username,
		Password:            req.Password,
		WebDAVBaseURL:       req.WebDAVBaseURL,
		WebDAVUsername:      req.WebDAVUsername,
		WebDAVPassword:      req.WebDAVPassword,
		Category:            req.Category,
		Priority:            req.Priority,
		PollIntervalSeconds: req.PollInterval,
		TimeoutSeconds:      req.Timeout,
		Config:              req.Config,
	}
	engine, err := usenetengine.NewFromSettings(engineSettings, &http.Client{Timeout: 12 * time.Second})
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Configuration failed: %v", err),
		})
		return
	}

	testJobID := usenetEngineStatusProbeJobID(engineSettings)
	if _, err := engine.Status(ctx, testJobID); err != nil {
		if hint := decypharrAuthHint(engineSettings, err); hint != "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   hint,
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("SAB-compatible API check failed: %v", err),
		})
		return
	}
	// The built-in mediastorm engine server has no categories and does not
	// implement SAB's get_config, so there is nothing to validate there.
	isMediastormEngine := strings.EqualFold(strings.TrimSpace(engineSettings.Type), "mediastorm")
	var remoteConfig *usenetEngineRemoteConfigResponse
	if !isMediastormEngine {
		remoteConfig, err = getUsenetEngineRemoteConfig(ctx, engineSettings)
	}
	if err != nil {
		if hint := decypharrAuthHint(engineSettings, err); hint != "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   hint,
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("SAB-compatible config check failed: %v", err),
		})
		return
	}
	categoryValidationMessage := ""
	if err := validateUsenetEngineRemoteConfig(engineSettings, remoteConfig); err != nil {
		if strings.EqualFold(strings.TrimSpace(engineSettings.Type), "decypharr") {
			if explanation, explainErr := explainUsenetEngineRemoteConfigMismatch(ctx, engineSettings); explainErr == nil && explanation != "" {
				categoryValidationMessage = explanation
			} else {
				categoryValidationMessage = fmt.Sprintf("Decypharr did not advertise category %q through the SAB-compatible config API; continuing because Decypharr accepts categories during submission and playback discovers completed NZBs under the WebDAV nzbs folder.", usenetEngineCategoryForAdminTest(engineSettings))
			}
		} else {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("SAB-compatible config check failed: %v", err),
			})
			return
		}
	}
	if err := testUsenetEngineWebDAV(ctx, engineSettings); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("WebDAV check failed: %v", err),
		})
		return
	}
	webDAVSampleMessage := sampleAdminWebDAVRootMessage(ctx, engineSettings)
	categoryLocationMessage := categoryValidationMessage
	if categoryLocationMessage == "" {
		categoryLocationMessage, _ = discoverUsenetEngineWebDAVCategory(ctx, engineSettings)
	}
	pathMappingVerified := false
	pathMappingMessage := categoryLocationMessage
	cleanupArtifactURL := ""
	if testMode == "full" {
		var err error
		var fullResult testUsenetEngineNZBResult
		fullResult, err = testUsenetEngineWithNZB(ctx, engineSettings, engine)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Test NZB validation failed: %v", err),
			})
			return
		}
		pathMappingMessage = combineAdminTestMessages(pathMappingMessage, fullResult.Message)
		cleanupArtifactURL = fullResult.ArtifactURL
		pathMappingVerified = true
	} else {
		var err error
		var historyMappingMessage string
		pathMappingVerified, historyMappingMessage, err = testUsenetEnginePathMapping(ctx, engineSettings)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("WebDAV path mapping check failed: %v", err),
			})
			return
		}
		pathMappingMessage = combineAdminTestMessages(pathMappingMessage, historyMappingMessage)
	}

	message := "SAB-compatible API and WebDAV are reachable"
	if pathMappingVerified {
		message = "SAB-compatible API, WebDAV, and completed-path mapping are valid"
	}
	if pathMappingMessage != "" {
		message += "; " + pathMappingMessage
	}
	if webDAVSampleMessage != "" {
		message += "; " + webDAVSampleMessage
	}
	response := map[string]interface{}{
		"success": true,
		"message": message,
	}
	if cleanupArtifactURL != "" {
		response["cleanup"] = map[string]interface{}{
			"available":    true,
			"artifactUrl":  cleanupArtifactURL,
			"description":  "The test artifact was verified on WebDAV and can be deleted.",
			"buttonLabel":  "Attempt Delete",
			"successText":  "Test artifact deleted from WebDAV",
			"endpointPath": "/admin/api/test/usenet-engine/delete-artifact",
		}
	}
	json.NewEncoder(w).Encode(response)
}

func (h *AdminUIHandler) DeleteUsenetEngineTestArtifact(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req TestUsenetEngineRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Invalid request body",
		})
		return
	}
	engineSettings := config.UsenetEngineSettings{
		Name:           req.Name,
		Type:           req.Type,
		BaseURL:        req.BaseURL,
		APIPath:        req.APIPath,
		APIKey:         req.APIKey,
		Username:       req.Username,
		Password:       req.Password,
		WebDAVBaseURL:  req.WebDAVBaseURL,
		WebDAVUsername: req.WebDAVUsername,
		WebDAVPassword: req.WebDAVPassword,
		Category:       req.Category,
		Priority:       req.Priority,
		Config:         req.Config,
	}
	artifactURL := strings.TrimSpace(req.ArtifactURL)
	if artifactURL == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "artifactUrl is required",
		})
		return
	}
	if err := validateUsenetEngineCleanupArtifactURL(engineSettings, artifactURL); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := deleteUsenetEngineMappedWebDAVURL(ctx, engineSettings, artifactURL); err != nil {
		if isDecypharrWebDAVDeleteUnsupported(engineSettings, err) {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "Decypharr does not support WebDAV delete for this test artifact; leaving it in place is expected.",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("WebDAV delete failed: %v", err),
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Test artifact deleted from WebDAV",
	})
}

func isDecypharrWebDAVDeleteUnsupported(engine config.UsenetEngineSettings, err error) bool {
	if err == nil || !strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "WebDAV delete returned HTTP 500") ||
		strings.Contains(message, "WebDAV delete returned HTTP 405") ||
		strings.Contains(message, "WebDAV delete returned HTTP 501")
}

func decypharrAuthHint(engine config.UsenetEngineSettings, err error) string {
	if !strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") || err == nil {
		return ""
	}
	if !strings.Contains(err.Error(), "Host and token are required for authentication") {
		return ""
	}
	return "Decypharr rejected the SAB-compatible API because Decypharr login/auth is enabled. Enter Decypharr's login username and password in API Username and API Password, or use the Arr host/token pair Decypharr expects for SAB clients."
}

func usenetEngineStatusProbeJobID(engine config.UsenetEngineSettings) string {
	engineType := strings.ToLower(strings.TrimSpace(engine.Type))
	if engineType == "nzbdav" || engineType == "nzbdavex" {
		return "00000000-0000-4000-8000-000000000000"
	}
	return "strmr-connection-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

func testUsenetEngineWebDAV(ctx context.Context, engine config.UsenetEngineSettings) error {
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" {
		return fmt.Errorf("webdavBaseUrl is required")
	}
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", base, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Depth", "0")
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "PROPFIND", req)
	if err != nil {
		return fmt.Errorf("send PROPFIND request: %w", err)
	}
	defer resp.Body.Close()
	// Prefix-routed servers (e.g. the built-in engine's /webdav/) 404 the
	// slash-less collection URL; retry once with a trailing slash.
	if resp.StatusCode == http.StatusNotFound && !strings.HasSuffix(base, "/") {
		slashReq, slashErr := http.NewRequestWithContext(ctx, "PROPFIND", base+"/", nil)
		if slashErr != nil {
			return fmt.Errorf("build request: %w", slashErr)
		}
		slashReq.Header.Set("Depth", "0")
		if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
			slashReq.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
		}
		slashResp, slashErr := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "PROPFIND", slashReq)
		if slashErr == nil {
			defer slashResp.Body.Close()
			if slashResp.StatusCode != http.StatusNotFound {
				base += "/"
				resp = slashResp
			}
		}
	}
	if resp.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	if resp.StatusCode == http.StatusNotImplemented {
		fallbackReq, fallbackErr := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
		if fallbackErr != nil {
			return fmt.Errorf("build GET fallback: %w", fallbackErr)
		}
		if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
			fallbackReq.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
		}
		fallbackResp, fallbackErr := (&http.Client{Timeout: 12 * time.Second}).Do(fallbackReq)
		if fallbackErr != nil {
			return fmt.Errorf("send GET fallback request: %w", fallbackErr)
		}
		defer fallbackResp.Body.Close()
		if fallbackResp.StatusCode >= 200 && fallbackResp.StatusCode < 400 {
			return nil
		}
		return fmt.Errorf("GET returned HTTP %d", fallbackResp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("PROPFIND returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func discoverUsenetEngineWebDAVCategory(ctx context.Context, engine config.UsenetEngineSettings) (string, error) {
	category := usenetEngineCategoryForAdminTest(engine)
	if category == "" {
		return "", nil
	}
	completeDir := usenetEngineCompleteDirForAdminTest(engine)
	rootEntries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil {
		return "", err
	}
	for _, entry := range rootEntries {
		if !entry.IsDir {
			continue
		}
		if strings.EqualFold(entry.Name, category) {
			if completeDir != "" {
				children, childErr := listAdminWebDAVDirectory(ctx, engine, entry.URL)
				if childErr == nil {
					for _, child := range children {
						if child.IsDir && strings.EqualFold(child.Name, completeDir) {
							return fmt.Sprintf("WebDAV category scan found %q", path.Join(category, completeDir)), nil
						}
					}
				}
			}
			return fmt.Sprintf("WebDAV category scan found %q", category), nil
		}
		if completeDir != "" && strings.EqualFold(entry.Name, completeDir) {
			return fmt.Sprintf("WebDAV category scan found %q", completeDir), nil
		}
	}
	return "", nil
}

func sampleAdminWebDAVRootMessage(ctx context.Context, engine config.UsenetEngineSettings) string {
	entries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil || len(entries) == 0 {
		return ""
	}
	limit := len(entries)
	if limit > 6 {
		limit = 6
	}
	names := make([]string, 0, limit)
	for _, entry := range entries[:limit] {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			continue
		}
		if entry.IsDir {
			name += "/"
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return ""
	}
	suffix := ""
	if len(entries) > limit {
		suffix = fmt.Sprintf(" and %d more", len(entries)-limit)
	}
	return fmt.Sprintf("WebDAV root sample: %s%s", strings.Join(names, ", "), suffix)
}

func listAdminWebDAVDirectory(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string) ([]adminWebDAVEntry, error) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", ensureAdminTrailingSlash(directoryURL), strings.NewReader(`<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:getcontentlength/><D:resourcetype/></D:prop></D:propfind>`))
	if err != nil {
		return nil, fmt.Errorf("build WebDAV listing request: %w", err)
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "Directory listing", req)
	if err != nil {
		return nil, fmt.Errorf("send WebDAV listing request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("WebDAV listing returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var multi adminWebDAVMultiStatus
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&multi); err != nil {
		return nil, fmt.Errorf("parse WebDAV listing: %w", err)
	}
	baseURL, err := url.Parse(ensureAdminTrailingSlash(directoryURL))
	if err != nil {
		return nil, fmt.Errorf("parse WebDAV listing URL: %w", err)
	}
	entries := make([]adminWebDAVEntry, 0, len(multi.Responses))
	for _, response := range multi.Responses {
		entryURL := resolveAdminWebDAVHref(baseURL, response.Href)
		if entryURL == "" || sameAdminURLPath(entryURL, baseURL.String()) {
			continue
		}
		prop := response.firstOKProp()
		name := strings.TrimSpace(prop.DisplayName)
		if name == "" {
			if parsed, parseErr := url.Parse(entryURL); parseErr == nil {
				name = path.Base(strings.TrimRight(parsed.Path, "/"))
			}
		}
		if name == "" || name == "." || name == "/" {
			continue
		}
		entries = append(entries, adminWebDAVEntry{
			Name:  name,
			URL:   entryURL,
			IsDir: prop.ResourceType.Collection != nil || strings.HasSuffix(entryURL, "/"),
		})
	}
	return entries, nil
}

type adminWebDAVEntry struct {
	Name  string
	URL   string
	IsDir bool
}

type adminWebDAVMultiStatus struct {
	Responses []adminWebDAVResponse `xml:"response"`
}

type adminWebDAVResponse struct {
	Href     string                 `xml:"href"`
	PropStat []adminWebDAVPropStats `xml:"propstat"`
}

type adminWebDAVPropStats struct {
	Status string          `xml:"status"`
	Prop   adminWebDAVProp `xml:"prop"`
}

type adminWebDAVProp struct {
	DisplayName  string                  `xml:"displayname"`
	ResourceType adminWebDAVResourceType `xml:"resourcetype"`
}

type adminWebDAVResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (r adminWebDAVResponse) firstOKProp() adminWebDAVProp {
	for _, propStat := range r.PropStat {
		if strings.Contains(propStat.Status, " 200 ") || strings.HasPrefix(propStat.Status, "HTTP/1.1 200") || strings.TrimSpace(propStat.Status) == "" {
			return propStat.Prop
		}
	}
	if len(r.PropStat) > 0 {
		return r.PropStat[0].Prop
	}
	return adminWebDAVProp{}
}

func usenetEngineCategoryForAdminTest(engine config.UsenetEngineSettings) string {
	category := strings.TrimSpace(engine.Category)
	if category == "" {
		category = strings.TrimSpace(engine.Config["webdavCategory"])
	}
	if category == "" && strings.EqualFold(strings.TrimSpace(engine.Type), "altmount") {
		category = "Default"
	}
	return category
}

func usenetEngineCompleteDirForAdminTest(engine config.UsenetEngineSettings) string {
	completeDir := strings.Trim(strings.TrimSpace(engine.Config["webdavCompleteDir"]), "/")
	if completeDir == "" && strings.EqualFold(strings.TrimSpace(engine.Type), "altmount") {
		completeDir = "complete"
	}
	return completeDir
}

func ensureAdminTrailingSlash(rawURL string) string {
	if strings.HasSuffix(rawURL, "/") {
		return rawURL
	}
	return rawURL + "/"
}

func resolveAdminWebDAVHref(baseURL *url.URL, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	parsed, err := url.Parse(href)
	if err != nil {
		return ""
	}
	return baseURL.ResolveReference(parsed).String()
}

func sameAdminURLPath(a, b string) bool {
	parsedA, errA := url.Parse(a)
	parsedB, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.TrimRight(parsedA.Path, "/") == strings.TrimRight(parsedB.Path, "/")
}

type usenetEngineHistoryResponse struct {
	History struct {
		Slots []usenetEngineHistorySlot `json:"slots"`
	} `json:"history"`
}

type usenetEngineHistorySlot struct {
	Status      string `json:"status"`
	Name        string `json:"name"`
	NZBName     string `json:"nzb_name"`
	StoragePath string `json:"storage_path"`
	Storage     string `json:"storage"`
	Path        string `json:"path"`
	Category    string `json:"category"`
	Cat         string `json:"cat"`
}

type usenetEngineRemoteConfigResponse struct {
	Config struct {
		Misc       map[string]interface{}       `json:"misc"`
		Categories []usenetEngineRemoteCategory `json:"categories"`
	} `json:"config"`
}

type usenetEngineRemoteCategory struct {
	Name string `json:"name"`
	Dir  string `json:"dir"`
}

func getUsenetEngineRemoteConfig(ctx context.Context, engine config.UsenetEngineSettings) (*usenetEngineRemoteConfigResponse, error) {
	apiURL, err := usenetEngineAPIURL(engine, "get_config", nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build get_config request: %w", err)
	}
	applyUsenetEngineAPIAuth(req, engine)
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine", "get_config", req)
	if err != nil {
		return nil, fmt.Errorf("send get_config request: %w", err)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, fmt.Errorf("read get_config response: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("get_config returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var parsed usenetEngineRemoteConfigResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parse get_config response: %w", err)
	}
	return &parsed, nil
}

func validateUsenetEngineRemoteConfig(engine config.UsenetEngineSettings, remote *usenetEngineRemoteConfigResponse) error {
	if remote == nil {
		return nil
	}
	category := strings.TrimSpace(engine.Category)
	if category == "" {
		category = strings.TrimSpace(engine.Config["webdavCategory"])
	}
	if category == "" {
		return nil
	}
	for _, candidate := range remote.Config.Categories {
		if strings.EqualFold(strings.TrimSpace(candidate.Name), category) {
			return nil
		}
	}
	available := make([]string, 0, len(remote.Config.Categories))
	for _, candidate := range remote.Config.Categories {
		if strings.TrimSpace(candidate.Name) != "" {
			available = append(available, strings.TrimSpace(candidate.Name))
		}
	}
	if len(available) == 0 {
		return fmt.Errorf("configured category %q was not found in remote config", category)
	}
	return fmt.Errorf("configured category %q was not found in remote config; available categories: %s", category, strings.Join(available, ", "))
}

func explainUsenetEngineRemoteConfigMismatch(ctx context.Context, engine config.UsenetEngineSettings) (string, error) {
	if !strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
		return "", nil
	}
	category := usenetEngineCategoryForAdminTest(engine)
	if category == "" {
		return "", nil
	}
	rootEntries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil {
		return "", err
	}
	for _, entry := range rootEntries {
		if entry.IsDir && strings.EqualFold(entry.Name, category) {
			return fmt.Sprintf("%q is exposed as a Decypharr WebDAV custom folder, but Decypharr does not advertise custom folders as SAB-compatible categories. Category will still be sent when submitting NZBs; completed files are discovered under the WebDAV nzbs folder.", category), nil
		}
	}
	return "", nil
}

func testUsenetEnginePathMapping(ctx context.Context, engine config.UsenetEngineSettings) (bool, string, error) {
	outputPath, label, err := latestCompletedUsenetEngineOutputPath(ctx, engine)
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(outputPath) == "" {
		return false, "no completed history item was available to validate WebDAV path prefix", nil
	}
	mappedURL, prefixMatched, err := mapUsenetEngineOutputPathForAdminTest(engine, outputPath)
	if err != nil {
		return false, "", err
	}
	if err := testUsenetEngineMappedWebDAVURL(ctx, engine, mappedURL); err != nil {
		if suggestion, ok := inferAdminWebDAVPathPrefixMessage(ctx, engine, outputPath); ok {
			return true, suggestion, nil
		}
		if label != "" {
			return false, "", fmt.Errorf("%s mapped to %s: %w", label, mappedURL, err)
		}
		return false, "", err
	}
	return true, adminPathMappingMessage(engine, outputPath, prefixMatched), nil
}

func testUsenetEngineWithNZB(ctx context.Context, engine config.UsenetEngineSettings, client usenetengine.Engine) (testUsenetEngineNZBResult, error) {
	if len(bigBuckBunnyTestNZB) == 0 {
		return testUsenetEngineNZBResult{}, fmt.Errorf("embedded test NZB is empty")
	}
	testFileName := "strmr-connection-test-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".nzb"
	submit, err := client.SubmitNZB(ctx, usenetengine.SubmitRequest{
		FileName: testFileName,
		NZB:      bigBuckBunnyTestNZB,
		Category: strings.TrimSpace(engine.Category),
		Priority: strings.TrimSpace(engine.Priority),
	})
	if err != nil {
		return testUsenetEngineNZBResult{}, fmt.Errorf("submit test NZB: %w", err)
	}
	jobID := strings.TrimSpace(submit.JobID)
	if jobID == "" {
		return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB submission did not return a job id")
	}
	defer cleanupUsenetEngineTestJob(context.Background(), engine, client, jobID)

	timeout := 90 * time.Second
	if engine.TimeoutSeconds > 0 {
		timeout = time.Duration(engine.TimeoutSeconds) * time.Second
	}
	if timeout > 3*time.Minute {
		timeout = 3 * time.Minute
	}
	pollInterval := 2 * time.Second
	if engine.PollIntervalSeconds > 0 {
		pollInterval = time.Duration(engine.PollIntervalSeconds) * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastStatus *usenetengine.JobStatus
	for {
		if strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
			if message, ok, err := testDecypharrAdminWebDAVFallback(ctx, engine, testFileName); ok || err != nil {
				if err != nil {
					return testUsenetEngineNZBResult{}, err
				}
				return message, nil
			}
		}
		status, err := client.Status(ctx, jobID)
		if err != nil {
			return testUsenetEngineNZBResult{}, fmt.Errorf("poll test NZB status: %w", err)
		}
		lastStatus = status
		if status != nil {
			switch status.Status {
			case usenetengine.StatusCompleted:
				outputPath := strings.TrimSpace(status.OutputPath)
				if outputPath == "" {
					return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB completed without an output path")
				}
				mappedURL, prefixMatched, err := mapUsenetEngineOutputPathForAdminTest(engine, outputPath)
				if err != nil {
					return testUsenetEngineNZBResult{}, err
				}
				if err := testUsenetEngineMappedWebDAVURL(ctx, engine, mappedURL); err != nil {
					if prefix, inferredURL, ok := inferAdminWebDAVPathPrefix(ctx, engine, outputPath); ok {
						message := fmt.Sprintf("completed path matched WebDAV after stripping inferred Completed Path Prefix %q; save this value if playback still maps completed paths incorrectly (%s)", prefix, inferredURL)
						return testUsenetEngineNZBResult{
							Message:     combineAdminTestMessages(message, "test artifact remains available for optional cleanup"),
							ArtifactURL: inferredURL,
						}, nil
					}
					return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB completed path mapped to %s: %w", mappedURL, err)
				}
				return testUsenetEngineNZBResult{
					Message:     combineAdminTestMessages(adminPathMappingMessage(engine, outputPath, prefixMatched), "test artifact remains available for optional cleanup"),
					ArtifactURL: mappedURL,
				}, nil
			case usenetengine.StatusFailed:
				errMsg := strings.TrimSpace(status.Error)
				if errMsg == "" {
					errMsg = strings.TrimSpace(status.RawStatus)
				}
				if errMsg == "" {
					errMsg = "external engine reported failure"
				}
				return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB failed: %s", errMsg)
			}
		}
		if time.Now().After(deadline) {
			if lastStatus != nil {
				return testUsenetEngineNZBResult{}, fmt.Errorf("timed out waiting for test NZB completion; last status=%s progress=%.1f%%", lastStatus.Status, lastStatus.Progress)
			}
			return testUsenetEngineNZBResult{}, fmt.Errorf("timed out waiting for test NZB completion")
		}
		select {
		case <-ctx.Done():
			return testUsenetEngineNZBResult{}, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func testDecypharrAdminWebDAVFallback(ctx context.Context, engine config.UsenetEngineSettings, testFileName string) (testUsenetEngineNZBResult, bool, error) {
	baseName := strings.TrimSuffix(path.Base(strings.TrimSpace(testFileName)), path.Ext(strings.TrimSpace(testFileName)))
	if baseName == "" {
		return testUsenetEngineNZBResult{}, false, nil
	}
	candidates := []string{
		baseName,
		path.Join("nzbs", baseName),
		path.Join("__all__", baseName),
	}
	if category := usenetEngineCategoryForAdminTest(engine); category != "" {
		candidates = append(candidates, path.Join(category, baseName))
	}
	if prefix := strings.TrimSpace(engine.Config["webdavPathPrefix"]); prefix != "" {
		candidates = append(candidates, path.Join(prefix, "downloads", baseName))
	} else {
		candidates = append(candidates, path.Join("/mnt/decypharr/downloads", baseName))
	}

	for _, outputPath := range candidates {
		mappedURL, prefixMatched, err := mapUsenetEngineOutputPathForAdminTest(engine, outputPath)
		if err != nil {
			continue
		}
		if err := testUsenetEngineMappedWebDAVURL(ctx, engine, mappedURL); err != nil {
			continue
		}
		message := adminPathMappingMessage(engine, outputPath, prefixMatched)
		if message == "" {
			message = "completed path verified via Decypharr WebDAV fallback"
		} else {
			message += "; completed path verified via Decypharr WebDAV fallback"
		}
		return testUsenetEngineNZBResult{
			Message:     combineAdminTestMessages(message, "test artifact remains available for optional cleanup"),
			ArtifactURL: mappedURL,
		}, true, nil
	}
	return testUsenetEngineNZBResult{}, false, nil
}

func adminPathMappingMessage(engine config.UsenetEngineSettings, outputPath string, prefixMatched bool) string {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" {
		return ""
	}
	if prefixMatched {
		return "completed path matched webdavPathPrefix"
	}
	if strings.HasPrefix(outputPath, "http://") || strings.HasPrefix(outputPath, "https://") {
		return "completed path was an absolute URL; webdavPathPrefix was not used"
	}
	if !strings.HasPrefix(outputPath, "/") {
		location := strings.Trim(path.Dir(strings.Trim(outputPath, "/")), ".")
		location = strings.Trim(location, "/")
		if location != "" && location != "/" {
			return fmt.Sprintf("completed path is WebDAV-relative under %q; webdavPathPrefix was not used", location)
		}
		return "completed path is WebDAV-relative; webdavPathPrefix was not used"
	}
	return "completed path mapped to WebDAV without using webdavPathPrefix"
}

func inferAdminWebDAVPathPrefixMessage(ctx context.Context, engine config.UsenetEngineSettings, outputPath string) (string, bool) {
	prefix, mappedURL, ok := inferAdminWebDAVPathPrefix(ctx, engine, outputPath)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("completed path matched WebDAV after stripping inferred Completed Path Prefix %q; save this value if playback still maps completed paths incorrectly (%s)", prefix, mappedURL), true
}

func inferAdminWebDAVPathPrefix(ctx context.Context, engine config.UsenetEngineSettings, outputPath string) (string, string, bool) {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" || !strings.HasPrefix(outputPath, "/") {
		return "", "", false
	}
	rootEntries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil || len(rootEntries) == 0 {
		return "", "", false
	}
	parts := splitAdminPathParts(outputPath)
	if len(parts) < 2 {
		return "", "", false
	}
	for _, entry := range rootEntries {
		name := strings.Trim(strings.TrimSpace(entry.Name), "/")
		if name == "" {
			continue
		}
		for idx, part := range parts {
			if !strings.EqualFold(part, name) || idx == 0 {
				continue
			}
			prefix := "/" + strings.Join(parts[:idx], "/")
			candidateEngine := engine
			if candidateEngine.Config == nil {
				candidateEngine.Config = map[string]string{}
			} else {
				copied := make(map[string]string, len(candidateEngine.Config)+1)
				for key, value := range candidateEngine.Config {
					copied[key] = value
				}
				candidateEngine.Config = copied
			}
			candidateEngine.Config["webdavPathPrefix"] = prefix
			mappedURL, _, mapErr := mapUsenetEngineOutputPathForAdminTest(candidateEngine, outputPath)
			if mapErr != nil {
				continue
			}
			if testErr := testUsenetEngineMappedWebDAVURL(ctx, candidateEngine, mappedURL); testErr == nil {
				return prefix, mappedURL, true
			}
		}
	}
	return "", "", false
}

func splitAdminPathParts(value string) []string {
	raw := strings.Split(strings.Trim(value, "/"), "/")
	parts := make([]string, 0, len(raw))
	for _, part := range raw {
		part = strings.TrimSpace(part)
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

func combineAdminTestMessages(values ...string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			parts = append(parts, strings.TrimSpace(value))
		}
	}
	return strings.Join(parts, "; ")
}

func cleanupUsenetEngineTestJob(ctx context.Context, engine config.UsenetEngineSettings, client usenetengine.Engine, jobID string) {
	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_ = client.Delete(cleanupCtx, jobID)
	_ = deleteUsenetEngineHistoryJob(cleanupCtx, engine, jobID)
}

func deleteUsenetEngineHistoryJob(ctx context.Context, engine config.UsenetEngineSettings, jobID string) error {
	apiURL, err := usenetEngineAPIURL(engine, "history", url.Values{
		"name":    []string{"delete"},
		"nzo_ids": []string{jobID},
		"value":   []string{jobID},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, nil)
	if err != nil {
		return fmt.Errorf("build history cleanup request: %w", err)
	}
	applyUsenetEngineAPIAuth(req, engine)
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine", "history cleanup", req)
	if err != nil {
		return fmt.Errorf("send history cleanup request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("history cleanup returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func latestCompletedUsenetEngineOutputPath(ctx context.Context, engine config.UsenetEngineSettings) (string, string, error) {
	apiURL, err := usenetEngineAPIURL(engine, "history", url.Values{"limit": []string{"20"}})
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("build history request: %w", err)
	}
	applyUsenetEngineAPIAuth(req, engine)
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine", "history", req)
	if err != nil {
		return "", "", fmt.Errorf("send history request: %w", err)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return "", "", fmt.Errorf("read history response: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("history returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var parsed usenetEngineHistoryResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", "", fmt.Errorf("parse history response: %w", err)
	}
	for _, slot := range parsed.History.Slots {
		if !strings.EqualFold(strings.TrimSpace(slot.Status), "completed") {
			continue
		}
		outputPath := firstNonEmptyString(slot.StoragePath, slot.Storage, slot.Path)
		if outputPath == "" {
			continue
		}
		label := firstNonEmptyString(slot.NZBName, slot.Name, slot.Category, slot.Cat)
		return outputPath, label, nil
	}
	return "", "", nil
}

func usenetEngineAPIURL(engine config.UsenetEngineSettings, mode string, extra url.Values) (string, error) {
	baseURL, apiPath := splitAdminUsenetEngineAPIEndpoint(engine)
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse baseUrl: %w", err)
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + strings.TrimLeft(apiPath, "/")
	q := base.Query()
	q.Set("mode", mode)
	q.Set("output", "json")
	if strings.TrimSpace(engine.APIKey) != "" {
		q.Set("apikey", strings.TrimSpace(engine.APIKey))
	}
	if strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
		if strings.TrimSpace(engine.Username) != "" {
			q.Set("ma_username", strings.TrimSpace(engine.Username))
		}
		if strings.TrimSpace(engine.Password) != "" {
			q.Set("ma_password", strings.TrimSpace(engine.Password))
		}
	}
	for key, values := range extra {
		for _, value := range values {
			q.Add(key, value)
		}
	}
	base.RawQuery = q.Encode()
	return base.String(), nil
}

func splitAdminUsenetEngineAPIEndpoint(engine config.UsenetEngineSettings) (string, string) {
	baseURL := strings.TrimSpace(engine.BaseURL)
	apiPath := strings.TrimSpace(engine.APIPath)
	if apiPath == "" {
		if strings.EqualFold(strings.TrimSpace(engine.Type), "altmount") || strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
			apiPath = "/sabnzbd/api"
		} else {
			apiPath = "/api"
		}
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return baseURL, apiPath
	}
	pathValue := strings.TrimRight(parsed.Path, "/")
	candidates := []string{apiPath, "/sabnzbd/api", "/api"}
	seen := map[string]bool{}
	for _, candidate := range candidates {
		candidate = strings.TrimRight(strings.TrimSpace(candidate), "/")
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if pathValue == candidate || strings.HasSuffix(pathValue, candidate) {
			rootPath := strings.TrimRight(strings.TrimSuffix(pathValue, candidate), "/")
			parsed.Path = rootPath
			parsed.RawQuery = ""
			parsed.Fragment = ""
			return strings.TrimRight(parsed.String(), "/"), candidate
		}
	}
	return baseURL, apiPath
}

func applyUsenetEngineAPIAuth(req *http.Request, engine config.UsenetEngineSettings) {
	if engine.Username != "" || engine.Password != "" {
		req.SetBasicAuth(engine.Username, engine.Password)
	}
	if strings.TrimSpace(engine.APIKey) != "" {
		req.Header.Set("X-Api-Key", strings.TrimSpace(engine.APIKey))
		if strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(engine.APIKey))
		}
	}
}

func mapUsenetEngineOutputPathForAdminTest(engine config.UsenetEngineSettings, outputPath string) (string, bool, error) {
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" {
		return "", false, fmt.Errorf("webdavBaseUrl is required")
	}
	relative := strings.TrimSpace(outputPath)
	prefixMatched := false
	if prefix := strings.TrimSpace(engine.Config["webdavPathPrefix"]); prefix != "" {
		if rel, ok := trimAdminPathPrefix(relative, prefix); ok {
			relative = rel
			prefixMatched = true
		}
	}
	if !prefixMatched {
		relative = adminUsenetEngineWebDAVRelativePath(relative)
	}
	relative = strings.TrimLeft(relative, "/")
	if relative == "" {
		return "", prefixMatched, fmt.Errorf("recent completed path %q mapped to an empty WebDAV path", outputPath)
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", prefixMatched, fmt.Errorf("parse webdavBaseUrl: %w", err)
	}
	baseURL.Path = joinAdminURLPath(strings.TrimRight(baseURL.Path, "/"), relative)
	baseURL.RawQuery = ""
	baseURL.Fragment = ""
	return baseURL.String(), prefixMatched, nil
}

func adminUsenetEngineWebDAVRelativePath(outputPath string) string {
	outputPath = strings.TrimSpace(outputPath)
	for _, prefix := range []string{"/mnt/davex", "/mnt/nzbdav"} {
		if rel, ok := trimAdminPathPrefix(outputPath, prefix); ok {
			return rel
		}
	}
	for _, marker := range []string{"/webdav/", "/completed-symlinks/", "/completed-downloads/", "/content/", "/__all__/", "/nzbs/"} {
		if idx := strings.Index(outputPath, marker); idx >= 0 {
			if marker == "/webdav/" {
				return outputPath[idx+len(marker):]
			}
			return outputPath[idx+1:]
		}
	}
	return outputPath
}

func trimAdminPathPrefix(value, prefix string) (string, bool) {
	cleanValue := "/" + strings.Trim(strings.TrimSpace(value), "/")
	cleanPrefix := "/" + strings.Trim(strings.TrimSpace(prefix), "/")
	if cleanPrefix == "/" {
		return strings.TrimLeft(cleanValue, "/"), true
	}
	if strings.EqualFold(cleanValue, cleanPrefix) {
		return "", true
	}
	if strings.HasPrefix(strings.ToLower(cleanValue), strings.ToLower(cleanPrefix)+"/") {
		return strings.TrimLeft(cleanValue[len(cleanPrefix):], "/"), true
	}
	return "", false
}

func joinAdminURLPath(basePath, relPath string) string {
	basePath = strings.TrimRight(basePath, "/")
	relPath = strings.TrimLeft(relPath, "/")
	if basePath == "" {
		return "/" + relPath
	}
	if relPath == "" {
		return basePath
	}
	return basePath + "/" + relPath
}

func testUsenetEngineMappedWebDAVURL(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) error {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", rawURL, nil)
	if err != nil {
		return fmt.Errorf("build mapped WebDAV request: %w", err)
	}
	req.Header.Set("Depth", "0")
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "Mapped path check", req)
	if err != nil {
		return fmt.Errorf("send mapped WebDAV request: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusMultiStatus, http.StatusMethodNotAllowed:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("mapped WebDAV path returned HTTP %d; check WebDAV credentials", resp.StatusCode)
	case http.StatusNotFound:
		return fmt.Errorf("mapped WebDAV path returned HTTP 404; check webdavPathPrefix and webdavBaseUrl")
	default:
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return nil
		}
		return fmt.Errorf("mapped WebDAV path returned HTTP %d", resp.StatusCode)
	}
}

func deleteUsenetEngineMappedWebDAVURL(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, rawURL, nil)
	if err != nil {
		return fmt.Errorf("build WebDAV delete request: %w", err)
	}
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 15 * time.Second}, "Usenet Engine WebDAV", "Delete artifact", req)
	if err != nil {
		return fmt.Errorf("send WebDAV delete request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if bodyText := strings.TrimSpace(string(body)); bodyText != "" {
		return fmt.Errorf("WebDAV delete returned HTTP %d: %s", resp.StatusCode, bodyText)
	}
	return fmt.Errorf("WebDAV delete returned HTTP %d", resp.StatusCode)
}

func validateUsenetEngineCleanupArtifactURL(engine config.UsenetEngineSettings, artifactURL string) error {
	artifact, err := url.Parse(strings.TrimSpace(artifactURL))
	if err != nil || artifact.Scheme == "" || artifact.Host == "" {
		return fmt.Errorf("artifactUrl must be an absolute WebDAV URL")
	}
	base, err := url.Parse(strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return fmt.Errorf("webdavBaseUrl must be an absolute URL")
	}
	if !strings.EqualFold(artifact.Scheme, base.Scheme) || !strings.EqualFold(artifact.Host, base.Host) {
		return fmt.Errorf("artifactUrl must be under the configured WebDAV Root Location")
	}
	basePath := strings.TrimRight(base.EscapedPath(), "/")
	artifactPath := artifact.EscapedPath()
	if basePath == "" {
		basePath = "/"
	}
	if basePath == "/" {
		if !strings.HasPrefix(artifactPath, "/") {
			return fmt.Errorf("artifactUrl must be under the configured WebDAV Root Location")
		}
		return nil
	}
	if artifactPath != basePath && !strings.HasPrefix(artifactPath, basePath+"/") {
		return fmt.Errorf("artifactUrl must be under the configured WebDAV Root Location")
	}
	return nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// TestDebridProviderRequest represents a request to test a debrid provider
type TestDebridProviderRequest struct {
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	APIKey       string `json:"apiKey"`
	ProxyEnabled bool   `json:"proxyEnabled"`
	ProxyURL     string `json:"proxyUrl"`
}

func (r TestDebridProviderRequest) providerSettings() config.DebridProviderSettings {
	return config.DebridProviderSettings{
		Name:         r.Name,
		Provider:     r.Provider,
		APIKey:       r.APIKey,
		Enabled:      true,
		ProxyEnabled: r.ProxyEnabled,
		ProxyURL:     r.ProxyURL,
	}
}

// ProfileWithPinStatus represents a profile with its PIN status
type ProfileWithPinStatus struct {
	ID                 string    `json:"id"`
	AccountID          string    `json:"accountId,omitempty"`
	Name               string    `json:"name"`
	Color              string    `json:"color,omitempty"`
	IconURL            string    `json:"iconUrl,omitempty"`
	HasPin             bool      `json:"hasPin"`
	HasIcon            bool      `json:"hasIcon"`
	IsKidsProfile      bool      `json:"isKidsProfile"`
	AllowShareLinks    bool      `json:"allowShareLinks"`
	ActivityPrivacy    string    `json:"activityPrivacy"`
	KidsMode           string    `json:"kidsMode,omitempty"`
	KidsMaxRating      string    `json:"kidsMaxRating,omitempty"`
	KidsMaxMovieRating string    `json:"kidsMaxMovieRating,omitempty"`
	KidsMaxTVRating    string    `json:"kidsMaxTVRating,omitempty"`
	KidsAllowedLists   []string  `json:"kidsAllowedLists,omitempty"`
	TraktAccountID     string    `json:"traktAccountId,omitempty"`
	MdblistAccountID   string    `json:"mdblistAccountId,omitempty"`
	SimklAccountID     string    `json:"simklAccountId,omitempty"`
	ScrobAccountID     string    `json:"scrobAccountId,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

// GetProfiles returns all profiles with their PIN status (for admin dashboard)
func (h *AdminUIHandler) GetProfiles(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)

	// Admin shows ALL profiles, regular accounts only see their own
	users := h.getScopedUsers(isAdmin, accountID)
	profiles := make([]ProfileWithPinStatus, len(users))
	for i, u := range users {
		profiles[i] = ProfileWithPinStatus{
			ID:                 u.ID,
			AccountID:          u.AccountID,
			Name:               u.Name,
			Color:              u.Color,
			IconURL:            u.IconURL,
			HasPin:             u.HasPin(),
			HasIcon:            u.HasIcon(),
			IsKidsProfile:      u.IsKidsProfile,
			AllowShareLinks:    u.AllowShareLinks,
			ActivityPrivacy:    models.NormalizeActivityPrivacy(u.ActivityPrivacy),
			KidsMode:           u.KidsMode,
			KidsMaxRating:      u.KidsMaxRating,
			KidsMaxMovieRating: u.KidsMaxMovieRating,
			KidsMaxTVRating:    u.KidsMaxTVRating,
			KidsAllowedLists:   u.KidsAllowedLists,
			TraktAccountID:     u.TraktAccountID,
			MdblistAccountID:   u.MdblistAccountID,
			SimklAccountID:     u.SimklAccountID,
			ScrobAccountID:     u.ScrobAccountID,
			CreatedAt:          u.CreatedAt,
			UpdatedAt:          u.UpdatedAt,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profiles)
}

// SetProfilePinRequest represents a request to set a profile's PIN
type SetProfilePinRequest struct {
	Pin string `json:"pin"`
}

// SetProfilePin sets a profile's PIN
func (h *AdminUIHandler) SetProfilePin(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetProfilePinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	user, err := h.usersService.SetPin(profileID, req.Pin)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "required") || strings.Contains(err.Error(), "at least") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		ActivityPrivacy:    models.NormalizeActivityPrivacy(user.ActivityPrivacy),
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// ClearProfilePin removes a profile's PIN
func (h *AdminUIHandler) ClearProfilePin(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	user, err := h.usersService.ClearPin(profileID)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		ActivityPrivacy:    models.NormalizeActivityPrivacy(user.ActivityPrivacy),
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// CreateProfileRequest represents a request to create a profile
type CreateProfileRequest struct {
	Name          string `json:"name"`
	Color         string `json:"color,omitempty"`
	AccountId     string `json:"accountId,omitempty"`
	IsKidsProfile bool   `json:"isKidsProfile,omitempty"`
}

// CreateProfile creates a new profile (admin can create for any account)
func (h *AdminUIHandler) CreateProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	var req CreateProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	targetAccountID := req.AccountId
	if isAdmin {
		if strings.TrimSpace(targetAccountID) == "" {
			http.Error(w, "accountId parameter required", http.StatusBadRequest)
			return
		}
	} else {
		if strings.TrimSpace(targetAccountID) != "" && strings.TrimSpace(targetAccountID) != accountID {
			http.Error(w, "cannot create profiles for another account", http.StatusForbidden)
			return
		}
		targetAccountID = accountID
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	user, err := h.usersService.CreateForAccount(targetAccountID, req.Name)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "required") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	// Set color if provided
	if req.Color != "" {
		if colored, colorErr := h.usersService.SetColor(user.ID, req.Color); colorErr != nil {
			// Log but don't fail - profile was created
			log.Printf("[admin] failed to set color for new profile %s: %v", user.ID, colorErr)
		} else {
			user = colored
		}
	}

	// Set kids profile flag if requested
	if req.IsKidsProfile {
		user, err = h.usersService.SetKidsProfile(user.ID, true)
		if err != nil {
			log.Printf("[admin] failed to set kids profile for new profile %s: %v", user.ID, err)
		} else if h.userSettingsService != nil {
			if _, settingsErr := h.userSettingsService.ApplyKidsProfileDefaults(user.ID); settingsErr != nil {
				log.Printf("[admin] failed to apply kids profile defaults for %s: %v", user.ID, settingsErr)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		AccountID:          user.AccountID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// RenameProfileRequest represents a request to rename a profile
type RenameProfileRequest struct {
	Name string `json:"name"`
}

// RenameProfile renames a profile
func (h *AdminUIHandler) RenameProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req RenameProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.usersService.Rename(profileID, req.Name)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "required") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// DeleteProfile deletes a profile
func (h *AdminUIHandler) DeleteProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}
	if rejectScheduledTaskProfileDeletion(w, h.configManager, profileID) {
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	err := h.usersService.Delete(profileID)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "last") {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// SetProfileColorRequest represents a request to set a profile's color
type SetProfileColorRequest struct {
	Color string `json:"color"`
}

// SetProfileColor updates a profile's color
func (h *AdminUIHandler) SetProfileColor(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetProfileColorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.usersService.SetColor(profileID, req.Color)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if errors.Is(err, users.ErrInvalidColor) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// SetKidsProfileRequest represents a request to set a profile's kids mode
type SetKidsProfileRequest struct {
	IsKidsProfile bool `json:"isKidsProfile"`
}

// SetKidsProfile updates a profile's kids mode flag
func (h *AdminUIHandler) SetKidsProfile(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetKidsProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}

	user, err := h.usersService.SetKidsProfile(profileID, req.IsKidsProfile)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if req.IsKidsProfile && h.userSettingsService != nil {
		if _, err := h.userSettingsService.ApplyKidsProfileDefaults(profileID); err != nil {
			log.Printf("[admin] failed to apply kids profile defaults for %s: %v", profileID, err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// SetProfileIconRequest represents a request to set a profile's icon URL
type SetProfileIconRequest struct {
	IconURL string `json:"iconUrl"`
}

// SetProfileIcon downloads an image from the provided URL and sets it as the profile icon
func (h *AdminUIHandler) SetProfileIcon(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req SetProfileIconRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	user, err := h.usersService.SetIconURL(profileID, req.IconURL)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "download") {
			status = http.StatusBadGateway
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// ClearProfileIcon removes the profile icon
func (h *AdminUIHandler) ClearProfileIcon(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	user, err := h.usersService.ClearIconURL(profileID)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// UploadProfileIcon accepts a multipart form upload and sets it as the profile icon
func (h *AdminUIHandler) UploadProfileIcon(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	// Parse multipart form with 5MB limit
	if err := r.ParseMultipartForm(5 << 20); err != nil {
		http.Error(w, "File too large or invalid form", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("icon")
	if err != nil {
		http.Error(w, "icon file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	// Read file data
	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	// Get content type from header or detect from file
	contentType := header.Header.Get("Content-Type")
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = http.DetectContentType(data)
	}

	user, err := h.usersService.SetIconFile(profileID, data, contentType)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ProfileWithPinStatus{
		ID:                 user.ID,
		Name:               user.Name,
		Color:              user.Color,
		IconURL:            user.IconURL,
		HasPin:             user.HasPin(),
		HasIcon:            user.HasIcon(),
		IsKidsProfile:      user.IsKidsProfile,
		KidsMode:           user.KidsMode,
		KidsMaxRating:      user.KidsMaxRating,
		KidsMaxMovieRating: user.KidsMaxMovieRating,
		KidsMaxTVRating:    user.KidsMaxTVRating,
		KidsAllowedLists:   user.KidsAllowedLists,
		CreatedAt:          user.CreatedAt,
		UpdatedAt:          user.UpdatedAt,
	})
}

// ServeProfileIcon serves the profile icon image file
func (h *AdminUIHandler) ServeProfileIcon(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	iconPath, err := h.usersService.GetIconPath(profileID)
	if err != nil {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	if iconPath == "" {
		http.Error(w, "No icon set for this profile", http.StatusNotFound)
		return
	}

	// Determine content type from extension
	contentType := "image/png"
	if strings.HasSuffix(iconPath, ".jpg") || strings.HasSuffix(iconPath, ".jpeg") {
		contentType = "image/jpeg"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeFile(w, r, iconPath)
}

// ============================================
// yt-dlp Cookies Upload (Experimental)
// ============================================

// ytdlpCookiesPath returns the path where the yt-dlp cookies file is stored.
func (h *AdminUIHandler) ytdlpCookiesPath() string {
	return filepath.Join(filepath.Dir(h.settingsPath), "yt-dlp-cookies.txt")
}

// GetYTDLPCookiesStatus returns whether a yt-dlp cookies file has been uploaded.
func (h *AdminUIHandler) GetYTDLPCookiesStatus(w http.ResponseWriter, r *http.Request) {
	cookiesPath := h.ytdlpCookiesPath()
	info, err := os.Stat(cookiesPath)
	exists := err == nil

	resp := map[string]interface{}{
		"uploaded": exists,
	}
	if exists {
		resp["fileName"] = "yt-dlp-cookies.txt"
		resp["fileSize"] = info.Size()
		resp["uploadedAt"] = info.ModTime()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// UploadYTDLPCookies accepts a Netscape-format cookies file for yt-dlp.
func (h *AdminUIHandler) UploadYTDLPCookies(w http.ResponseWriter, r *http.Request) {
	// Parse multipart form with 1MB limit (cookie files are small text files)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, "File too large or invalid form", http.StatusBadRequest)
		return
	}

	file, _, err := r.FormFile("cookies")
	if err != nil {
		http.Error(w, "cookies file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	// Basic validation: should be a text file, check for Netscape cookie format markers
	content := string(data)
	if !strings.Contains(content, "\t") {
		http.Error(w, "Invalid cookie file format. Expected Netscape/Mozilla cookie format (tab-separated fields).", http.StatusBadRequest)
		return
	}

	cookiesPath := h.ytdlpCookiesPath()
	if err := os.WriteFile(cookiesPath, data, 0600); err != nil {
		log.Printf("[admin] failed to save yt-dlp cookies: %v", err)
		http.Error(w, "Failed to save cookies file", http.StatusInternalServerError)
		return
	}

	log.Printf("[admin] yt-dlp cookies file uploaded (%d bytes)", len(data))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"uploaded": true,
		"fileSize": len(data),
	})
}

// DeleteYTDLPCookies removes the yt-dlp cookies file.
func (h *AdminUIHandler) DeleteYTDLPCookies(w http.ResponseWriter, r *http.Request) {
	cookiesPath := h.ytdlpCookiesPath()
	if err := os.Remove(cookiesPath); err != nil && !os.IsNotExist(err) {
		log.Printf("[admin] failed to delete yt-dlp cookies: %v", err)
		http.Error(w, "Failed to delete cookies file", http.StatusInternalServerError)
		return
	}

	log.Printf("[admin] yt-dlp cookies file deleted")

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"uploaded": false,
	})
}

// ============================================
// Account Management Handlers (Master Only)
// ============================================

// AdminAccountWithProfiles represents an account with its associated profiles for admin UI
type AdminAccountWithProfiles struct {
	ID         string        `json:"id"`
	Username   string        `json:"username"`
	IsMaster   bool          `json:"isMaster"`
	MaxStreams int           `json:"maxStreams"`
	ExpiresAt  *time.Time    `json:"expiresAt,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
	UpdatedAt  time.Time     `json:"updatedAt"`
	Profiles   []models.User `json:"profiles"`
}

// GetUserAccounts returns all user accounts with their profiles
func (h *AdminUIHandler) GetUserAccounts(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	accountsList := h.accountsService.List()
	result := make([]AdminAccountWithProfiles, 0, len(accountsList))
	for _, acc := range accountsList {
		if !isAdmin && acc.ID != accountID {
			continue
		}
		profiles := h.usersService.ListForAccount(acc.ID)
		result = append(result, AdminAccountWithProfiles{
			ID:         acc.ID,
			Username:   acc.Username,
			IsMaster:   acc.IsMaster,
			MaxStreams: acc.MaxStreams,
			ExpiresAt:  acc.ExpiresAt,
			CreatedAt:  acc.CreatedAt,
			UpdatedAt:  acc.UpdatedAt,
			Profiles:   profiles,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"accounts": result,
	})
}

// AdminCreateAccountRequest represents a request to create a new account
type AdminCreateAccountRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// CreateUserAccount creates a new user account
func (h *AdminUIHandler) CreateUserAccount(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	var req AdminCreateAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	account, err := h.accountsService.Create(req.Username, req.Password)
	if err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrUsernameExists {
			status = http.StatusConflict
		} else if err == accounts.ErrUsernameRequired || err == accounts.ErrPasswordRequired {
			status = http.StatusBadRequest
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Auto-create a default profile for the new account
	if h.usersService != nil {
		if _, err := h.usersService.CreateForAccount(account.ID, req.Username); err != nil {
			fmt.Printf("Warning: failed to auto-create profile for account %s: %v\n", account.ID, err)
		}
	}

	profiles := []models.User{}
	if h.usersService != nil {
		profiles = h.usersService.ListForAccount(account.ID)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(AdminAccountWithProfiles{
		ID:        account.ID,
		Username:  account.Username,
		IsMaster:  account.IsMaster,
		CreatedAt: account.CreatedAt,
		UpdatedAt: account.UpdatedAt,
		Profiles:  profiles,
	})
}

// DeleteUserAccount deletes an account
func (h *AdminUIHandler) DeleteUserAccount(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}

	// Revoke all sessions for this account
	if h.sessionsService != nil {
		h.sessionsService.RevokeAllForAccount(accountID)
	}

	if err := h.accountsService.Delete(accountID); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		} else if err == accounts.ErrCannotDeleteMaster || err == accounts.ErrCannotDeleteLastAcct {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// ResetPasswordRequest represents a request to reset an account's password
type ResetPasswordRequest struct {
	NewPassword string `json:"newPassword"`
}

// ResetUserAccountPassword resets an account's password
func (h *AdminUIHandler) ResetUserAccountPassword(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}
	isAdmin, ownedAccountID, _, _ := h.getPageRoleInfo(r)
	if !isAdmin && accountID != ownedAccountID {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}

	var req ResetPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if !h.requireParentAuthorization(w, r) {
		return
	}
	if err := h.accountsService.UpdatePassword(accountID, req.NewPassword); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		} else if err == accounts.ErrPasswordRequired {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	// Revoke all sessions for this account (force re-login)
	if h.sessionsService != nil {
		h.sessionsService.RevokeAllForAccount(accountID)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "password reset"})
}

// SetAccountMaxStreams updates the max concurrent streams for an account.
func (h *AdminUIHandler) SetAccountMaxStreams(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}

	var req struct {
		MaxStreams int `json:"maxStreams"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := h.accountsService.SetMaxStreams(accountID, req.MaxStreams); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "max streams updated"})
}

// TransferAdmin moves administrator status to another account and invalidates
// sessions for both accounts so cached session roles cannot outlive the change.
func (h *AdminUIHandler) TransferAdmin(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}
	if !h.requireAdminScope(w, r) {
		return
	}

	var req struct {
		AccountID string `json:"accountId"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	_, sourceID, _, _ := h.getPageRoleInfo(r)
	targetID := strings.TrimSpace(req.AccountID)
	if targetID == "" {
		http.Error(w, "accountId is required", http.StatusBadRequest)
		return
	}
	if err := h.accountsService.TransferMaster(sourceID, targetID); err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, accounts.ErrAccountNotFound):
			status = http.StatusNotFound
		case errors.Is(err, accounts.ErrAlreadyMaster), errors.Is(err, accounts.ErrAccountExpired):
			status = http.StatusBadRequest
		case errors.Is(err, accounts.ErrMasterChanged):
			status = http.StatusForbidden
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if h.sessionsService != nil {
		h.sessionsService.RevokeAllForAccount(sourceID)
		h.sessionsService.RevokeAllForAccount(targetID)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":  "admin transferred",
		"adminId": targetID,
	})
}

// SetProfileAllowShareLinks grants or revokes a profile's permission to create
// shareable playback links. Master-only.
func (h *AdminUIHandler) SetProfileAllowShareLinks(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	var req struct {
		AllowShareLinks bool `json:"allowShareLinks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if _, err := h.usersService.SetAllowShareLinks(profileID, req.AllowShareLinks); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "share permission updated"})
}

// SetProfileActivityPrivacy updates a profile's privacy choice for shared
// server activity shelves.
func (h *AdminUIHandler) SetProfileActivityPrivacy(w http.ResponseWriter, r *http.Request) {
	if h.usersService == nil {
		http.Error(w, "Users service not available", http.StatusInternalServerError)
		return
	}

	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}
	if ok, _ := h.requireProfileScope(w, r, profileID); !ok {
		return
	}

	var req struct {
		ActivityPrivacy string `json:"activityPrivacy"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	profile, err := h.usersService.SetActivityPrivacy(profileID, req.ActivityPrivacy)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, users.ErrUserNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, users.ErrActivityPrivacy) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// RenameAccountRequest represents a request to rename an account
type RenameAccountRequest struct {
	Username string `json:"username"`
}

// RenameUserAccount changes an account's username
func (h *AdminUIHandler) RenameUserAccount(w http.ResponseWriter, r *http.Request) {
	if h.accountsService == nil {
		http.Error(w, "Accounts service not available", http.StatusInternalServerError)
		return
	}

	accountID := r.URL.Query().Get("accountId")
	if accountID == "" {
		http.Error(w, "accountId parameter required", http.StatusBadRequest)
		return
	}
	isAdmin, ownedAccountID, _, _ := h.getPageRoleInfo(r)
	if !isAdmin && accountID != ownedAccountID {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}

	var req RenameAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := h.accountsService.Rename(accountID, req.Username); err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrAccountNotFound {
			status = http.StatusNotFound
		} else if err == accounts.ErrUsernameRequired {
			status = http.StatusBadRequest
		} else if err == accounts.ErrUsernameExists {
			status = http.StatusConflict
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Get the updated account
	account, _ := h.accountsService.Get(accountID)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id":       account.ID,
		"username": account.Username,
		"isMaster": account.IsMaster,
	})
}

// AdminReassignProfileRequest represents a request to reassign a profile to a different account
type AdminReassignProfileRequest struct {
	AccountID string `json:"accountId"`
}

// ReassignProfile moves a profile to a different account
func (h *AdminUIHandler) ReassignProfile(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.usersService == nil || h.accountsService == nil {
		http.Error(w, "Services not available", http.StatusInternalServerError)
		return
	}

	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Error(w, "profileId parameter required", http.StatusBadRequest)
		return
	}

	var req AdminReassignProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Verify target account exists
	if _, ok := h.accountsService.Get(req.AccountID); !ok {
		http.Error(w, "Target account not found", http.StatusNotFound)
		return
	}

	profile, err := h.usersService.Reassign(profileID, req.AccountID)
	if err != nil {
		status := http.StatusInternalServerError
		if err == users.ErrUserNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profile)
}

// HasDefaultPassword returns whether the master account has the default password
func (h *AdminUIHandler) HasDefaultPassword(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	if h.accountsService == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"hasDefaultPassword": false})
		return
	}

	hasDefault := h.accountsService.HasDefaultPassword()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"hasDefaultPassword": hasDefault})
}

// InvitationResponse represents an invitation in API responses
type InvitationResponse struct {
	ID                    string     `json:"id"`
	Token                 string     `json:"token"`
	URL                   string     `json:"url"`
	ExpiresAt             time.Time  `json:"expiresAt"`
	AccountExpiresInHours int        `json:"accountExpiresInHours"`
	RemoteAccessInviteID  string     `json:"remoteAccessInviteId,omitempty"`
	ConnectionCode        string     `json:"connectionCode,omitempty"`
	UsedAt                *time.Time `json:"usedAt,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
}

// CreateInvitationRequest represents a request to create an invitation
type CreateInvitationRequest struct {
	ExpiresInHours           int    `json:"expiresInHours"`
	AccountExpiresInHours    int    `json:"accountExpiresInHours"` // 0 = permanent
	CreateConnectionInvite   bool   `json:"createConnectionInvite"`
	ConnectionInvitePeerName string `json:"connectionInvitePeerName"`
}

// ListInvitations returns all invitations
func (h *AdminUIHandler) ListInvitations(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	invs := h.invitationsService.List()
	result := make([]InvitationResponse, len(invs))

	// Build base URL from request
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	if fwdProto := r.Header.Get("X-Forwarded-Proto"); fwdProto != "" {
		scheme = fwdProto
	}
	host := r.Host
	if fwdHost := r.Header.Get("X-Forwarded-Host"); fwdHost != "" {
		host = fwdHost
	}
	baseURL := fmt.Sprintf("%s://%s", scheme, host)

	for i, inv := range invs {
		result[i] = InvitationResponse{
			ID:                    inv.ID,
			Token:                 inv.Token,
			URL:                   fmt.Sprintf("%s/register?token=%s", baseURL, inv.Token),
			ExpiresAt:             inv.ExpiresAt,
			AccountExpiresInHours: inv.AccountExpiresInHours,
			RemoteAccessInviteID:  inv.RemoteAccessInviteID,
			ConnectionCode:        inv.ConnectionCode,
			UsedAt:                inv.UsedAt,
			CreatedAt:             inv.CreatedAt,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"invitations": result,
	})
}

// CreateInvitation creates a new invitation link
func (h *AdminUIHandler) CreateInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	session := h.getSession(r)
	if session == nil {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	var req CreateInvitationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Default to 7 days if not specified
		req.ExpiresInHours = 168
	}

	if req.ExpiresInHours <= 0 {
		req.ExpiresInHours = 168 // 7 days
	}

	expiresIn := time.Duration(req.ExpiresInHours) * time.Hour
	opts := invitations.CreateOptions{AccountExpiresInHours: req.AccountExpiresInHours}
	if req.CreateConnectionInvite {
		if h.remoteAccessService == nil {
			http.Error(w, "Remote access service not available", http.StatusInternalServerError)
			return
		}
		peerName := strings.TrimSpace(req.ConnectionInvitePeerName)
		if peerName == "" {
			peerName = "Invited account"
		}
		remoteInv, err := h.remoteAccessService.CreateInvite(r.Context(), session.AccountID, remoteaccess.CreateInviteRequest{
			PeerName:  peerName,
			ExpiresIn: expiresIn,
		})
		if err != nil {
			http.Error(w, "Failed to create connection invitation: "+err.Error(), http.StatusInternalServerError)
			return
		}
		opts.RemoteAccessInviteID = remoteInv.ID
		opts.ConnectionCode = remoteInv.ConnectionCode
	}
	inv, err := h.invitationsService.CreateWithOptions(session.AccountID, expiresIn, opts)
	if err != nil {
		http.Error(w, "Failed to create invitation", http.StatusInternalServerError)
		return
	}

	// Build URL
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	if fwdProto := r.Header.Get("X-Forwarded-Proto"); fwdProto != "" {
		scheme = fwdProto
	}
	host := r.Host
	if fwdHost := r.Header.Get("X-Forwarded-Host"); fwdHost != "" {
		host = fwdHost
	}
	baseURL := fmt.Sprintf("%s://%s", scheme, host)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(InvitationResponse{
		ID:                    inv.ID,
		Token:                 inv.Token,
		URL:                   fmt.Sprintf("%s/register?token=%s", baseURL, inv.Token),
		ExpiresAt:             inv.ExpiresAt,
		AccountExpiresInHours: inv.AccountExpiresInHours,
		RemoteAccessInviteID:  inv.RemoteAccessInviteID,
		ConnectionCode:        inv.ConnectionCode,
		CreatedAt:             inv.CreatedAt,
	})
}

// DeleteInvitation deletes an invitation
func (h *AdminUIHandler) DeleteInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	invitationID := r.URL.Query().Get("invitationId")
	if invitationID == "" {
		http.Error(w, "invitationId parameter required", http.StatusBadRequest)
		return
	}

	inv, err := h.invitationsService.Get(invitationID)
	if err != nil && err != invitations.ErrInvitationNotFound {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if err := h.invitationsService.Delete(invitationID); err != nil {
		status := http.StatusInternalServerError
		if err == invitations.ErrInvitationNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if inv.RemoteAccessInviteID != "" && inv.UsedAt == nil && h.remoteAccessService != nil {
		if err := h.remoteAccessService.RevokeInvite(r.Context(), inv.RemoteAccessInviteID); err != nil {
			log.Printf("[admin] failed to revoke paired remote access invite %s for invitation %s: %v", inv.RemoteAccessInviteID, inv.ID, err)
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// ValidateInvitation checks if an invitation token is valid (public endpoint)
func (h *AdminUIHandler) ValidateInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil {
		http.Error(w, "Invitations service not available", http.StatusInternalServerError)
		return
	}

	token := r.URL.Query().Get("token")
	if token == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": false, "error": "token parameter required"})
		return
	}

	err := h.invitationsService.Validate(token)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": false, "error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	inv, err := h.invitationsService.GetByToken(token)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"valid": true})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"valid":          true,
		"connectionCode": inv.ConnectionCode,
	})
}

// RegisterWithInvitationRequest represents a request to register using an invitation
type RegisterWithInvitationRequest struct {
	Token           string `json:"token"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	ConfirmPassword string `json:"confirmPassword"`
}

// RegisterWithInvitation creates a new account using an invitation token (public endpoint)
func (h *AdminUIHandler) RegisterWithInvitation(w http.ResponseWriter, r *http.Request) {
	if h.invitationsService == nil || h.accountsService == nil {
		http.Error(w, "Services not available", http.StatusInternalServerError)
		return
	}

	var req RegisterWithInvitationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Invalid request body"})
		return
	}

	// Validate passwords match
	if req.Password != req.ConfirmPassword {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Passwords do not match"})
		return
	}

	// Validate the invitation token
	if err := h.invitationsService.Validate(req.Token); err != nil {
		status := http.StatusBadRequest
		if err == invitations.ErrInvitationNotFound {
			status = http.StatusNotFound
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Retrieve the invitation to check account expiry settings
	inv, err := h.invitationsService.GetByToken(req.Token)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to retrieve invitation"})
		return
	}

	// Create the account (with optional expiry)
	var expiresAt *time.Time
	if inv.AccountExpiresInHours > 0 {
		t := time.Now().UTC().Add(time.Duration(inv.AccountExpiresInHours) * time.Hour)
		expiresAt = &t
	}
	account, err := h.accountsService.CreateWithExpiry(req.Username, req.Password, expiresAt)
	if err != nil {
		status := http.StatusInternalServerError
		if err == accounts.ErrUsernameExists {
			status = http.StatusConflict
		} else if err == accounts.ErrUsernameRequired || err == accounts.ErrPasswordRequired {
			status = http.StatusBadRequest
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Auto-create a default profile for the new account
	if h.usersService != nil {
		if _, err := h.usersService.CreateForAccount(account.ID, req.Username); err != nil {
			fmt.Printf("Warning: failed to auto-create profile for account %s: %v\n", account.ID, err)
		}
	}

	// Mark the invitation as used
	if err := h.invitationsService.MarkUsed(req.Token, account.ID); err != nil {
		// Log the error but don't fail - account was already created
		fmt.Printf("Warning: failed to mark invitation as used: %v\n", err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":        true,
		"message":        "Account created successfully. You can now log in.",
		"connectionCode": inv.ConnectionCode,
	})
}

// ClearMetadataCache clears all cached metadata files
func (h *AdminUIHandler) ClearMetadataCache(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	if err := h.metadataService.ClearCache(); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	log.Printf("[admin] metadata cache cleared by user request")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Metadata cache cleared"})
}

type clearDatabaseDataRequest struct {
	Dataset      string `json:"dataset"`
	Confirmation string `json:"confirmation"`
}

var databaseDeletionConfirmations = map[string]string{
	"watch_history":     "DELETE WATCH HISTORY",
	"playback_progress": "DELETE PLAYBACK PROGRESS",
	"watchlists":        "DELETE WATCHLISTS",
}

// ClearDatabaseData permanently removes one supported category of profile
// data. Route-level master authentication and server-side typed confirmation
// protect this destructive operation.
func (h *AdminUIHandler) ClearDatabaseData(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.databaseMaintenance == nil {
		jsonError(w, "database maintenance is not available", http.StatusServiceUnavailable)
		return
	}

	var req clearDatabaseDataRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	requiredConfirmation, ok := databaseDeletionConfirmations[req.Dataset]
	if !ok {
		jsonError(w, "unsupported database dataset", http.StatusBadRequest)
		return
	}
	if req.Confirmation != requiredConfirmation {
		jsonError(w, "confirmation text does not match", http.StatusBadRequest)
		return
	}

	var (
		deleted int
		err     error
	)
	switch req.Dataset {
	case "watch_history":
		deleted, err = h.databaseMaintenance.ClearWatchHistory()
	case "playback_progress":
		deleted, err = h.databaseMaintenance.ClearPlaybackProgress()
	case "watchlists":
		deleted, err = h.databaseMaintenance.ClearWatchlists()
	}
	if err != nil {
		log.Printf("[admin] failed to clear database dataset %s: %v", req.Dataset, err)
		jsonError(w, "failed to delete database data", http.StatusInternalServerError)
		return
	}

	log.Printf("[admin] permanently deleted database dataset %s (%d entries)", req.Dataset, deleted)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"dataset": req.Dataset,
		"deleted": deleted,
	})
}

// GetCacheManagerStatus returns the current status of the background metadata cache manager.
func (h *AdminUIHandler) GetCacheManagerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	json.NewEncoder(w).Encode(h.metadataService.GetCacheManagerStatus())
}

// RefreshTrendingCache triggers an immediate refresh of the trending metadata cache.
func (h *AdminUIHandler) RefreshTrendingCache(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	h.metadataService.RefreshTrendingCache()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Refresh started"})
}

// GetTopTenWorkerStatus returns the current status of the background API top ten worker.
func (h *AdminUIHandler) GetTopTenWorkerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	json.NewEncoder(w).Encode(h.metadataService.GetTopTenWorkerStatus())
}

// RefreshTopTenWorker triggers an immediate refresh of the cached API top ten data.
func (h *AdminUIHandler) RefreshTopTenWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.metadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	h.metadataService.TriggerTopTenRefresh()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Refresh started"})
}

// GetCalendarWorkerStatus returns the current status of the calendar background worker.
func (h *AdminUIHandler) GetCalendarWorkerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.calendarService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "calendar service not available"})
		return
	}
	json.NewEncoder(w).Encode(h.calendarService.GetStatus())
}

// RefreshCalendar triggers an immediate refresh of the calendar data.
func (h *AdminUIHandler) RefreshCalendar(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.calendarService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "calendar service not available"})
		return
	}
	h.calendarService.Refresh()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Calendar refresh started"})
}

// GetWatchHistory returns watch history for a user (admin session auth)
// Supports pagination via query params: page (default 1), pageSize (default 50), mediaType (optional filter)
func (h *AdminUIHandler) GetWatchHistory(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "userId parameter required"})
		return
	}

	if h.historyService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "history service not available"})
		return
	}

	// Parse pagination params
	page := 1
	if p := r.URL.Query().Get("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}

	pageSize := 50
	if ps := r.URL.Query().Get("pageSize"); ps != "" {
		if parsed, err := strconv.Atoi(ps); err == nil && parsed > 0 {
			pageSize = parsed
		}
	}

	mediaTypeFilter := r.URL.Query().Get("mediaType")
	realOnly := !includeMarkedWatches(r)

	if userID == "all" {
		h.getAllScopedWatchHistory(w, r, page, pageSize, mediaTypeFilter, realOnly)
		return
	}

	result, err := h.historyService.ListWatchHistoryPaginated(userID, page, pageSize, mediaTypeFilter, realOnly)
	if err != nil {
		log.Printf("[admin] GetWatchHistory error for user %s: %v", userID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

type adminWatchHistoryItem struct {
	models.WatchHistoryItem
	ProfileID   string `json:"profileId,omitempty"`
	ProfileName string `json:"profileName,omitempty"`
}

type adminWatchHistoryPage struct {
	Items      []adminWatchHistoryItem `json:"items"`
	Total      int                     `json:"total"`
	Page       int                     `json:"page"`
	PageSize   int                     `json:"pageSize"`
	TotalPages int                     `json:"totalPages"`
}

func (h *AdminUIHandler) getAllScopedWatchHistory(w http.ResponseWriter, r *http.Request, page, pageSize int, mediaTypeFilter string, realOnly bool) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	scopedUsers := h.getScopedUsers(isAdmin, accountID)

	items := make([]adminWatchHistoryItem, 0)
	for _, user := range scopedUsers {
		userItems, err := h.historyService.ListWatchHistory(user.ID)
		if err != nil {
			log.Printf("[admin] GetWatchHistory error for user %s: %v", user.ID, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		// Collapse the same watch recorded under multiple identifier forms (absolute
		// vs seasonal episode numbering, tmdb- vs tvdb-form IDs), per profile, so it
		// shows once with the seasonal episode form.
		userItems = history.DedupeWatchHistory(userItems)
		if realOnly {
			userItems = history.FilterRealWatches(userItems)
		}
		for _, item := range userItems {
			if mediaTypeFilter != "" && item.MediaType != mediaTypeFilter {
				continue
			}
			items = append(items, adminWatchHistoryItem{
				WatchHistoryItem: item,
				ProfileID:        user.ID,
				ProfileName:      user.Name,
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].WatchedAt.Equal(items[j].WatchedAt) {
			if items[i].ProfileID == items[j].ProfileID {
				return items[i].ID < items[j].ID
			}
			return items[i].ProfileID < items[j].ProfileID
		}
		return items[i].WatchedAt.After(items[j].WatchedAt)
	})

	total := len(items)
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages < 1 {
		totalPages = 1
	}

	start := (page - 1) * pageSize
	end := start + pageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(adminWatchHistoryPage{
		Items:      items[start:end],
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	})
}

// GetContinueWatching returns continue watching items for a user (admin session auth)
func (h *AdminUIHandler) GetContinueWatching(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "userId parameter required"})
		return
	}

	if h.historyService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "history service not available"})
		return
	}

	if userID == "all" {
		h.getAllScopedContinueWatching(w, r)
		return
	}

	items, err := h.historyService.ListContinueWatching(userID)
	if err != nil {
		log.Printf("[admin] GetContinueWatching error for user %s: %v", userID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

type adminContinueWatchingItem struct {
	models.SeriesWatchState
	ProfileID   string `json:"profileId,omitempty"`
	ProfileName string `json:"profileName,omitempty"`
}

func (h *AdminUIHandler) getAllScopedContinueWatching(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	scopedUsers := h.getScopedUsers(isAdmin, accountID)

	items := make([]adminContinueWatchingItem, 0)
	for _, user := range scopedUsers {
		userItems, err := h.historyService.ListContinueWatching(user.ID)
		if err != nil {
			log.Printf("[admin] GetContinueWatching error for user %s: %v", user.ID, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		for _, item := range userItems {
			items = append(items, adminContinueWatchingItem{
				SeriesWatchState: item,
				ProfileID:        user.ID,
				ProfileName:      user.Name,
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			if items[i].ProfileID == items[j].ProfileID {
				return items[i].SeriesID < items[j].SeriesID
			}
			return items[i].ProfileID < items[j].ProfileID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

// TestSubtitlesRequest represents a request to test subtitle provider credentials.
type TestSubtitlesRequest struct {
	Username        string `json:"username"`
	Password        string `json:"password"`
	SubDLAPIKey     string `json:"subdlApiKey"`
	SubSourceAPIKey string `json:"subsourceApiKey"`
}

type subtitleProviderTestResult struct {
	Provider string `json:"provider"`
	Success  bool   `json:"success"`
	Message  string `json:"message,omitempty"`
	Error    string `json:"error,omitempty"`
}

// TestSubtitles tests configured subtitle provider credentials.
func (h *AdminUIHandler) TestSubtitles(w http.ResponseWriter, r *http.Request) {
	var req TestSubtitlesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	results := make([]subtitleProviderTestResult, 0, 3)

	if strings.TrimSpace(req.Username) != "" || strings.TrimSpace(req.Password) != "" {
		if strings.TrimSpace(req.Username) == "" || strings.TrimSpace(req.Password) == "" {
			results = append(results, subtitleProviderTestResult{
				Provider: "OpenSubtitles",
				Success:  false,
				Error:    "OpenSubtitles username and password are required",
			})
		} else {
			success, msg := testOpenSubtitlesCredentials(req.Username, req.Password)
			result := subtitleProviderTestResult{Provider: "OpenSubtitles", Success: success}
			if success {
				result.Message = msg
			} else {
				result.Error = msg
			}
			results = append(results, result)
		}
	}

	if strings.TrimSpace(req.SubDLAPIKey) != "" {
		success, msg := testSubDLAPIKey(req.SubDLAPIKey)
		result := subtitleProviderTestResult{Provider: "SubDL", Success: success}
		if success {
			result.Message = msg
		} else {
			result.Error = msg
		}
		results = append(results, result)
	}

	if strings.TrimSpace(req.SubSourceAPIKey) != "" {
		success, msg := testSubSourceAPIKey(req.SubSourceAPIKey)
		result := subtitleProviderTestResult{Provider: "SubSource", Success: success}
		if success {
			result.Message = msg
		} else {
			result.Error = msg
		}
		results = append(results, result)
	}

	if len(results) == 0 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "No subtitle providers configured",
			"results": results,
		})
		return
	}

	success := true
	failures := make([]string, 0)
	successes := make([]string, 0)
	for _, result := range results {
		if result.Success {
			successes = append(successes, result.Provider)
			continue
		}
		success = false
		if result.Error != "" {
			failures = append(failures, fmt.Sprintf("%s: %s", result.Provider, result.Error))
		} else {
			failures = append(failures, result.Provider)
		}
	}
	if success {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Subtitle provider test successful: %s", strings.Join(successes, ", ")),
			"results": results,
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": false,
		"error":   strings.Join(failures, "; "),
		"results": results,
	})
}

// TestMetadataRequest represents a request to test metadata API keys
type TestMetadataRequest struct {
	TVDBApiKey   string `json:"tvdbApiKey"`
	TMDBApiKey   string `json:"tmdbApiKey"`
	AIProvider   string `json:"aiProvider"`
	AIApiKey     string `json:"aiApiKey"`
	AIBaseURL    string `json:"aiBaseUrl"`
	AIModel      string `json:"aiModel"`
	GeminiApiKey string `json:"geminiApiKey"`
}

func normalizeAdminAIProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "gemini", "google", "google-gemini":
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

func buildAIValidationRequest(provider, apiKey, baseURL string) (string, *http.Request, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	providerName := "AI"
	endpoint := ""
	headers := map[string]string{}

	switch provider {
	case "openai":
		providerName = "OpenAI"
		if baseURL == "" {
			baseURL = "https://api.openai.com/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	case "anthropic":
		providerName = "Anthropic"
		if baseURL == "" {
			baseURL = "https://api.anthropic.com/v1"
		}
		endpoint = baseURL + "/models"
		headers["x-api-key"] = apiKey
		headers["anthropic-version"] = "2023-06-01"
	case "openrouter":
		providerName = "OpenRouter"
		if baseURL == "" {
			baseURL = "https://openrouter.ai/api/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	case "nanogpt":
		providerName = "NanoGPT"
		if baseURL == "" {
			baseURL = "https://nano-gpt.com/api/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	case "linkapi":
		providerName = "LinkAPI"
		if baseURL == "" {
			baseURL = "https://api.linkapi.org/v1"
		}
		endpoint = baseURL + "/models"
		headers["Authorization"] = "Bearer " + apiKey
	default:
		providerName = "Gemini"
		endpoint = "https://generativelanguage.googleapis.com/v1beta/models?key=" + apiKey
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return providerName, nil, fmt.Errorf("invalid AI server URL")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return providerName, req, nil
}

// TestMetadata tests metadata provider API keys by making lightweight validation requests
func (h *AdminUIHandler) TestMetadata(w http.ResponseWriter, r *http.Request) {
	var req TestMetadataRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	if req.AIApiKey == "" && req.GeminiApiKey != "" && normalizeAdminAIProvider(req.AIProvider) == "gemini" {
		req.AIProvider = "gemini"
		req.AIApiKey = req.GeminiApiKey
	}

	if req.TVDBApiKey == "" && req.TMDBApiKey == "" && req.AIApiKey == "" && normalizeAdminAIProvider(req.AIProvider) != "ollama" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "No API keys configured",
		})
		return
	}

	type providerResult struct {
		Provider string `json:"provider"`
		Success  bool   `json:"success"`
		Message  string `json:"message,omitempty"`
		Error    string `json:"error,omitempty"`
	}

	var results []providerResult
	allSuccess := true
	client := &http.Client{Timeout: 10 * time.Second}

	// Test TVDB API key
	if req.TVDBApiKey != "" {
		body, _ := json.Marshal(map[string]string{"apikey": req.TVDBApiKey})
		tvdbReq, _ := http.NewRequest(http.MethodPost, "https://api4.thetvdb.com/v4/login", bytes.NewReader(body))
		tvdbReq.Header.Set("Content-Type", "application/json")
		resp, err := apiusage.Do(client, "TVDB", "Credential validation", tvdbReq)
		if err != nil {
			results = append(results, providerResult{Provider: "TVDB", Success: false, Error: err.Error()})
			allSuccess = false
		} else {
			resp.Body.Close()
			if resp.StatusCode < 300 {
				results = append(results, providerResult{Provider: "TVDB", Success: true, Message: "Valid"})
			} else {
				results = append(results, providerResult{Provider: "TVDB", Success: false, Error: fmt.Sprintf("Authentication failed (%s)", resp.Status)})
				allSuccess = false
			}
		}
	} else {
		results = append(results, providerResult{Provider: "TVDB", Success: true, Message: "Not configured"})
	}

	// Test TMDB API key
	if req.TMDBApiKey != "" {
		tmdbReq, _ := http.NewRequest(http.MethodGet, "https://api.themoviedb.org/3/configuration?api_key="+req.TMDBApiKey, nil)
		resp, err := apiusage.Do(client, "TMDB", "Credential validation", tmdbReq)
		if err != nil {
			results = append(results, providerResult{Provider: "TMDB", Success: false, Error: urlredact.Error(err).Error()})
			allSuccess = false
		} else {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				results = append(results, providerResult{Provider: "TMDB", Success: true, Message: "Valid"})
			} else {
				results = append(results, providerResult{Provider: "TMDB", Success: false, Error: fmt.Sprintf("Authentication failed (%s)", resp.Status)})
				allSuccess = false
			}
		}
	} else {
		results = append(results, providerResult{Provider: "TMDB", Success: true, Message: "Not configured"})
	}

	// Ollama uses model availability rather than an API-key requirement.
	if normalizeAdminAIProvider(req.AIProvider) == "ollama" {
		err := validateOllama(r.Context(), client, req.AIBaseURL, req.AIModel, req.AIApiKey)
		result := providerResult{Provider: "Ollama", Success: err == nil, Message: "Server reachable; model available"}
		if err != nil {
			result.Error = err.Error()
			allSuccess = false
		}
		results = append(results, result)
	} else if req.AIApiKey != "" {
		aiProvider := normalizeAdminAIProvider(req.AIProvider)
		providerName, aiReq, err := buildAIValidationRequest(aiProvider, req.AIApiKey, req.AIBaseURL)
		var resp *http.Response
		if err == nil {
			resp, err = apiusage.Do(client, providerName, "Credential validation", aiReq.WithContext(r.Context()))
		}
		if err != nil {
			results = append(results, providerResult{Provider: providerName, Success: false, Error: urlredact.Error(err).Error()})
			allSuccess = false
		} else {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				results = append(results, providerResult{Provider: providerName, Success: true, Message: "Valid"})
			} else {
				results = append(results, providerResult{Provider: providerName, Success: false, Error: fmt.Sprintf("Authentication failed (%s)", resp.Status)})
				allSuccess = false
			}
		}
	} else {
		results = append(results, providerResult{Provider: "AI", Success: true, Message: "Not configured"})
	}

	// Build summary message
	var parts []string
	for _, r := range results {
		if r.Success {
			if r.Message == "Not configured" {
				parts = append(parts, r.Provider+": Not configured")
			} else {
				parts = append(parts, r.Provider+": OK")
			}
		} else {
			parts = append(parts, r.Provider+": "+r.Error)
		}
	}
	summary := strings.Join(parts, ", ")

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": allSuccess,
		"message": summary,
		"error":   summary,
		"results": results,
	})
}

// TestMDBListRequest represents a request to test an MDBList API key
type TestMDBListRequest struct {
	APIKey string `json:"apiKey"`
}

// TestMDBList tests an MDBList API key by querying a known IMDB ID
func (h *AdminUIHandler) TestMDBList(w http.ResponseWriter, r *http.Request) {
	var req TestMDBListRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	if req.APIKey == "" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "API key is required",
		})
		return
	}

	client := &http.Client{Timeout: 10 * time.Second}
	apiReq, _ := http.NewRequest(http.MethodGet, "https://api.mdblist.com/imdb/movie/tt0120338?apikey="+req.APIKey, nil)
	resp, err := apiusage.Do(client, "MDBList", "Credential validation", apiReq)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Connection failed: %v", urlredact.Error(err)),
		})
		return
	}
	resp.Body.Close()

	if resp.StatusCode == 200 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": "API key is valid",
		})
	} else if resp.StatusCode == http.StatusTooManyRequests {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Rate limited by MDBList API — try again in a minute",
		})
	} else {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Authentication failed (%s)", resp.Status),
		})
	}
}

// GetMDBListAccounts returns all configured MDBList accounts.
func (h *AdminUIHandler) GetMDBListAccounts(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	result := make([]config.MDBListAccount, 0, len(settings.MDBList.Accounts))
	for _, account := range settings.MDBList.Accounts {
		linkedUsers := h.usersService.GetUsersByMdblistAccountID(account.ID)
		if h.canAccessOwnedIntegration(r, account.OwnerAccountID, linkedUsers) {
			result = append(result, account)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// CreateMDBListAccount adds a new MDBList account.
func (h *AdminUIHandler) CreateMDBListAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		APIKey string `json:"apiKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if req.APIKey == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "API key is required"})
		return
	}

	account := config.MDBListAccount{
		ID:     uuid.New().String(),
		Name:   req.Name,
		APIKey: req.APIKey,
	}
	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		account.OwnerAccountID = accountID
	}

	if account.Name == "" {
		account.Name = "MDBList Account"
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.MDBList.Accounts = append(settings.MDBList.Accounts, account)

		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(account)
}

// DeleteMDBListAccount removes an MDBList account.
func (h *AdminUIHandler) DeleteMDBListAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	accountID := vars["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		account := settings.MDBList.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersByMdblistAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		settings.MDBList.RemoveAccount(accountID)
		for _, user := range h.usersService.GetUsersByMdblistAccountID(accountID) {
			_, _ = h.usersService.ClearMdblistAccountID(user.ID)
		}

		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// UpdateMDBListAccount updates an MDBList account's settings.
func (h *AdminUIHandler) UpdateMDBListAccount(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	accountID := vars["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	var req struct {
		Name   *string `json:"name,omitempty"`
		APIKey *string `json:"apiKey,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	var account *config.MDBListAccount
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		account = settings.MDBList.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersByMdblistAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}

		if req.Name != nil {
			account.Name = *req.Name
		}
		if req.APIKey != nil {
			account.APIKey = *req.APIKey
		}

		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(account)
}

// GetSimklAccounts returns all configured Simkl accounts.
func (h *AdminUIHandler) GetSimklAccounts(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	type simklAccountResponse struct {
		ID             string   `json:"id"`
		Name           string   `json:"name"`
		ClientID       string   `json:"clientId"`
		Username       string   `json:"username,omitempty"`
		Connected      bool     `json:"connected"`
		LinkedProfiles []string `json:"linkedProfiles,omitempty"`
	}
	resp := make([]simklAccountResponse, 0, len(settings.Simkl.Accounts))
	for _, account := range settings.Simkl.Accounts {
		users := h.usersService.GetUsersBySimklAccountID(account.ID)
		if !h.canAccessOwnedIntegration(r, account.OwnerAccountID, users) {
			continue
		}
		linkedProfiles := make([]string, 0, len(users))
		for _, user := range users {
			linkedProfiles = append(linkedProfiles, user.ID)
		}
		resp = append(resp, simklAccountResponse{
			ID:             account.ID,
			Name:           account.Name,
			ClientID:       account.ClientID,
			Username:       account.Username,
			Connected:      account.AccessToken != "",
			LinkedProfiles: linkedProfiles,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// CreateSimklAccount adds a new Simkl account.
func (h *AdminUIHandler) CreateSimklAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string `json:"name"`
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
		AccessToken  string `json:"accessToken"`
		Username     string `json:"username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	if req.ClientID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Client ID is required"})
		return
	}

	account := config.SimklAccount{
		ID:           uuid.New().String(),
		Name:         req.Name,
		ClientID:     req.ClientID,
		ClientSecret: req.ClientSecret,
		AccessToken:  req.AccessToken,
		Username:     req.Username,
	}
	if isAdmin, accountID, _, _ := h.getPageRoleInfo(r); !isAdmin {
		account.OwnerAccountID = accountID
	}
	if account.Name == "" {
		account.Name = "Simkl Account"
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.Simkl.Accounts = append(settings.Simkl.Accounts, account)
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(account)
}

// DeleteSimklAccount removes a Simkl account.
func (h *AdminUIHandler) DeleteSimklAccount(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		account := settings.Simkl.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		settings.Simkl.RemoveAccount(accountID)
		for _, user := range h.usersService.GetUsersBySimklAccountID(accountID) {
			_, _ = h.usersService.ClearSimklAccountID(user.ID)
		}
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// UpdateSimklAccount updates a Simkl account's settings.
func (h *AdminUIHandler) UpdateSimklAccount(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	if accountID == "" {
		http.Error(w, "Account ID required", http.StatusBadRequest)
		return
	}

	var req struct {
		Name         *string `json:"name,omitempty"`
		ClientID     *string `json:"clientId,omitempty"`
		ClientSecret *string `json:"clientSecret,omitempty"`
		AccessToken  *string `json:"accessToken,omitempty"`
		Username     *string `json:"username,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	var account *config.SimklAccount
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		account = settings.Simkl.GetAccountByID(accountID)
		if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
			http.Error(w, "Account not found", http.StatusNotFound)
			return errSettingsUpdateAborted
		}
		if req.Name != nil {
			account.Name = *req.Name
		}
		if req.ClientID != nil {
			account.ClientID = *req.ClientID
		}
		if req.ClientSecret != nil {
			account.ClientSecret = *req.ClientSecret
		}
		if req.AccessToken != nil {
			account.AccessToken = *req.AccessToken
		}
		if req.Username != nil {
			account.Username = *req.Username
		}
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(account)
}

// StartSimklAuth starts the Simkl PIN/device authorization flow.
func (h *AdminUIHandler) StartSimklAuth(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	account := settings.Simkl.GetAccountByID(accountID)
	if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
		http.Error(w, "Account not found", http.StatusNotFound)
		return
	}
	if account.ClientID == "" {
		http.Error(w, "Client ID not configured", http.StatusBadRequest)
		return
	}

	start, err := simkl.NewClient().StartAccountAuth(account.ID, account.ClientID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"userCode":        start.UserCode,
		"verificationUrl": start.VerificationURL,
		"expiresIn":       start.ExpiresIn,
		"interval":        start.Interval,
		"authVersion":     start.Version,
	})
}

// CheckSimklAuth polls the Simkl PIN/device flow until the account is authorized.
func (h *AdminUIHandler) CheckSimklAuth(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	userCode := strings.TrimSpace(mux.Vars(r)["userCode"])
	if userCode == "" {
		http.Error(w, "User code is required", http.StatusBadRequest)
		return
	}

	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	account := settings.Simkl.GetAccountByID(accountID)
	if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
		http.Error(w, "Account not found", http.StatusNotFound)
		return
	}
	if account.ClientID == "" {
		http.Error(w, "Client ID not configured", http.StatusBadRequest)
		return
	}

	result, err := simkl.NewClient().CheckAccountAuth(account.ID, account.ClientID, userCode)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !result.Done {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"authenticated": false})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		if fresh := settings.Simkl.GetAccountByID(accountID); fresh != nil {
			account = fresh
		}
		account.AccessToken = result.AccessToken
		account.RefreshToken = result.RefreshToken
		account.ExpiresAt = result.ExpiresAt
		account.AuthVersion = ""
		if result.Version == simkl.AuthVersionV2 {
			account.AuthVersion = simkl.AuthVersionV2
		}
		if result.UserID != "" {
			account.Username = result.UserID
		}
		settings.Simkl.UpdateAccount(*account)
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"authenticated": true})
}

// DisconnectSimklAccount clears the stored Simkl access token.
func (h *AdminUIHandler) DisconnectSimklAccount(w http.ResponseWriter, r *http.Request) {
	accountID := mux.Vars(r)["accountID"]
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	account := settings.Simkl.GetAccountByID(accountID)
	if account == nil || !h.canAccessOwnedIntegration(r, account.OwnerAccountID, h.usersService.GetUsersBySimklAccountID(accountID)) {
		http.Error(w, "Account not found", http.StatusNotFound)
		return
	}
	if account.AuthVersion == simkl.AuthVersionV2 {
		if err := simkl.NewClient().RevokeToken(account.ClientID, account.RefreshToken); err != nil {
			log.Printf("[simkl] revoke on disconnect failed for %s: %v", account.ID, err)
		}
	}
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		if fresh := settings.Simkl.GetAccountByID(accountID); fresh != nil {
			account = fresh
		}
		account.AccessToken = ""
		account.RefreshToken = ""
		account.ExpiresAt = 0
		account.AuthVersion = ""
		account.Username = ""
		settings.Simkl.UpdateAccount(*account)
		return nil
	}, func(err error) {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
	}, func(err error) {
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "connected": false})
}

// TestLiveTVRequest represents a request to test a Live TV connection
type TestLiveTVRequest struct {
	Mode                string `json:"mode"`
	PlaylistURL         string `json:"playlistUrl"`
	HDHomeRunHost       string `json:"hdhomerunHost,omitempty"`
	ManifestURL         string `json:"manifestUrl"`
	ProxyURL            string `json:"proxyUrl"`
	XtreamHost          string `json:"xtreamHost"`
	XtreamUsername      string `json:"xtreamUsername"`
	XtreamPassword      string `json:"xtreamPassword"`
	StalkerPortalURL    string `json:"stalkerPortalUrl"`
	StalkerMAC          string `json:"stalkerMac"`
	StalkerSerialNumber string `json:"stalkerSerialNumber"`
	StalkerDeviceID     string `json:"stalkerDeviceId"`
	StalkerDeviceID2    string `json:"stalkerDeviceId2"`
	StalkerSignature    string `json:"stalkerSignature"`
	StalkerModel        string `json:"stalkerModel"`
}

// TestLiveTV tests a Live TV source connection (M3U or Xtream)
func (h *AdminUIHandler) TestLiveTV(w http.ResponseWriter, r *http.Request) {
	var req TestLiveTVRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	client, err := netproxy.NewHTTPClient(15*time.Second, req.ProxyURL)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Invalid proxy URL: %v", err),
		})
		return
	}

	if req.Mode == "hdhomerun" {
		lineup, err := config.HDHomeRunURL(req.HDHomeRunHost, "/lineup.m3u")
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		req.PlaylistURL = lineup
		req.Mode = "m3u"
	}
	switch req.Mode {
	case "m3u":
		if req.PlaylistURL == "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Playlist URL is required",
			})
			return
		}
		resp, _, err := testLiveGetWithUserAgents(r.Context(), client, req.PlaylistURL, []string{liveStreamUserAgent, liveBrowserUserAgent})
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Playlist fetch returned HTTP %d", resp.StatusCode),
			})
			return
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to read playlist response: %v", err),
			})
			return
		}
		content := strings.TrimLeft(string(body), "\xef\xbb\xbf \t\r\n") // strip BOM and whitespace
		if strings.HasPrefix(content, "#EXTM3U") || strings.Contains(content, "#EXTINF") {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "Valid M3U playlist",
			})
		} else {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Response is not a valid M3U playlist (missing #EXTM3U header or #EXTINF entries)",
			})
		}

	case "xtream":
		if req.XtreamHost == "" || req.XtreamUsername == "" || req.XtreamPassword == "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Host, username, and password are required for Xtream",
			})
			return
		}
		host := strings.TrimRight(req.XtreamHost, "/")
		url := fmt.Sprintf("%s/player_api.php?username=%s&password=%s&action=get_live_categories",
			host, url.QueryEscape(req.XtreamUsername), url.QueryEscape(req.XtreamPassword))
		resp, workingUA, err := testLiveGetWithUserAgents(r.Context(), client, url, xtreamUserAgents)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Xtream API returned HTTP %d", resp.StatusCode),
			})
			return
		}
		var categories []interface{}
		if err := json.NewDecoder(resp.Body).Decode(&categories); err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid response from Xtream server (not valid JSON)",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected (%d categories, %s)", len(categories), workingUA),
		})

	case "stremio":
		if req.ManifestURL == "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Manifest URL is required for Stremio",
			})
			return
		}
		base := normalizeStremioBaseURL(req.ManifestURL)
		resp, _, err := testLiveGetWithUserAgents(r.Context(), client, base+"/manifest.json", []string{liveStreamUserAgent, liveBrowserUserAgent})
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= http.StatusBadRequest {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Manifest fetch returned HTTP %d", resp.StatusCode),
			})
			return
		}
		var manifest struct {
			Name     string `json:"name"`
			Catalogs []struct {
				ID string `json:"id"`
			} `json:"catalogs"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid response (not a valid Stremio manifest)",
			})
			return
		}
		if len(manifest.Catalogs) == 0 {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Addon manifest has no catalogs to build channels from",
			})
			return
		}
		name := strings.TrimSpace(manifest.Name)
		if name == "" {
			name = "Stremio addon"
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected to %s (%d catalogs)", name, len(manifest.Catalogs)),
		})

	case "stalker":
		probeCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		genreCount, err := probeStalkerPortal(probeCtx, stalkerSourceConfig{
			PortalURL: req.StalkerPortalURL, MAC: req.StalkerMAC,
			SerialNumber: req.StalkerSerialNumber, DeviceID: req.StalkerDeviceID,
			DeviceID2: req.StalkerDeviceID2, Signature: req.StalkerSignature,
			Model: req.StalkerModel, ProxyURL: req.ProxyURL,
		})
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": fmt.Sprintf("Connection failed: %v", err)})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": fmt.Sprintf("Connected and authenticated (%d genres)", genreCount)})

	default:
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "No Live TV mode configured",
		})
	}
}

func testLiveGetWithUserAgents(ctx context.Context, client *http.Client, requestURL string, userAgents []string) (*http.Response, string, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if len(userAgents) == 0 {
		userAgents = []string{liveStreamUserAgent}
	}

	var lastErr error
	for _, userAgent := range userAgents {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return nil, "", lastErr
			}
			return nil, "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(requestURL), nil)
		if err != nil {
			return nil, "", err
		}
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}

		resp, err := apiusage.Do(client, "Live TV", "Source fetch", req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= http.StatusBadRequest && len(userAgents) > 1 {
			lastErr = fmt.Errorf("request returned status %d with User-Agent %q", resp.StatusCode, userAgent)
			resp.Body.Close()
			continue
		}
		return resp, userAgent, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no User-Agent candidates configured")
	}
	return nil, "", lastErr
}

func testOpenSubtitlesCredentials(username, password string) (bool, string) {
	// OpenSubtitles.org's XML-RPC API is deprecated and no longer accepts
	// accounts created on OpenSubtitles.com, so log in through the same
	// subliminal OpenSubtitles.com REST provider that searches and downloads use.
	success, msg := testOpenSubtitlesSubliminal(username, password)
	if success {
		if msg == "" {
			msg = "OpenSubtitles.com login successful"
		}
		return true, msg
	}
	if msg == "" || msg == "unknown error" {
		msg = "Login failed - check your OpenSubtitles.com credentials"
	}
	return false, msg
}

func testSubDLAPIKey(apiKey string) (bool, string) {
	endpoint := "https://api.subdl.com/api/v1/subtitles?" + url.Values{
		"api_key":       {apiKey},
		"imdb_id":       {"tt1375666"},
		"languages":     {"EN"},
		"type":          {"movie"},
		"subs_per_page": {"1"},
	}.Encode()
	return testSubtitleJSONEndpoint(endpoint, nil, "SubDL")
}

func testSubSourceAPIKey(apiKey string) (bool, string) {
	endpoint := "https://api.subsource.net/api/v1/movies/search?" + url.Values{
		"searchType": {"imdb"},
		"imdb":       {"tt1375666"},
	}.Encode()
	return testSubtitleJSONEndpoint(endpoint, map[string]string{"X-API-Key": apiKey}, "SubSource")
}

func testSubtitleJSONEndpoint(endpoint string, headers map[string]string, provider string) (bool, string) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Sprintf("Failed to create request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "mediastorm/1.0")
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := apiusage.Do(client, provider, "Subtitle API test", req)
	if err != nil {
		return false, fmt.Sprintf("Connection failed: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return false, fmt.Sprintf("Failed to read response: %v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &errResp) == nil {
			if errResp.Message != "" {
				return false, errResp.Message
			}
			if errResp.Error != "" {
				return false, errResp.Error
			}
		}
		return false, fmt.Sprintf("%s API returned HTTP %d", provider, resp.StatusCode)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return false, fmt.Sprintf("Failed to parse %s response", provider)
	}
	if success, ok := result["success"].(bool); ok && !success {
		if msg, ok := result["message"].(string); ok && msg != "" {
			return false, msg
		}
		if msg, ok := result["error"].(string); ok && msg != "" {
			return false, msg
		}
		return false, fmt.Sprintf("%s API rejected the key", provider)
	}
	if status, ok := result["status"].(bool); ok && !status {
		if msg, ok := result["message"].(string); ok && msg != "" {
			return false, msg
		}
		if msg, ok := result["error"].(string); ok && msg != "" {
			return false, msg
		}
		return false, fmt.Sprintf("%s API rejected the key", provider)
	}

	return true, provider + " API key valid"
}

// testOpenSubtitlesSubliminal tests credentials using the subliminal Python library
// This is the same library used for actual subtitle searches
func testOpenSubtitlesSubliminal(username, password string) (bool, string) {
	pythonPath, err := runtimepaths.Python()
	if err != nil {
		return false, fmt.Sprintf("Python runtime unavailable: %v", err)
	}

	// Python script to test OpenSubtitles login using subliminal
	// Reads credentials from stdin to avoid exposing them in process listings
	script := `
import sys
import json
from subliminal import region
from subliminal.providers.opensubtitlescom import OpenSubtitlesComProvider

region.configure('dogpile.cache.memory')

try:
    params = json.loads(sys.stdin.read())
    provider = OpenSubtitlesComProvider(username=params['username'], password=params['password'])
    provider.initialize()
    try:
        # user_infos requires auth, so this performs the REST login.
        infos = provider.user_infos() or {}
    finally:
        provider.terminate()
    data = infos.get('data') or {}
    remaining = data.get('remaining_downloads')
    message = "OpenSubtitles.com login successful"
    if remaining is not None:
        message += " (%s downloads remaining today)" % remaining
    print(json.dumps({"success": True, "message": message}))
except Exception as e:
    error_msg = str(e)
    if "Unauthorized" in error_msg or "401" in error_msg or "authenticate" in error_msg:
        error_msg = "Invalid OpenSubtitles.com username or password"
    print(json.dumps({"success": False, "error": error_msg}))
`

	paramsJSON, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})

	cmd := exec.Command(pythonPath, "-c", script)
	cmd.Stdin = strings.NewReader(string(paramsJSON))
	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return false, string(exitErr.Stderr)
		}
		return false, err.Error()
	}

	var result struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return false, "Failed to parse response"
	}

	if result.Success {
		return true, result.Message
	}
	return false, result.Error
}

// TestDebridProvider tests a debrid provider by checking their API
func (h *AdminUIHandler) TestDebridProvider(w http.ResponseWriter, r *http.Request) {
	var req TestDebridProviderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.APIKey == "" {
		http.Error(w, "API Key is required", http.StatusBadRequest)
		return
	}

	// Every test request goes through the provider's proxy when enabled, so
	// the test proves the proxied path and never leaks the server IP.
	providerSettings := req.providerSettings()
	client, err := debrid.NewProviderHTTPClient(providerSettings, 15*time.Second)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	providerClient := func() (interface {
		GetAccountInfo(ctx context.Context) (*debrid.AccountInfo, error)
	}, error) {
		p, err := debrid.NewProviderFromSettings(providerSettings)
		if err != nil {
			return nil, err
		}
		infoClient, ok := p.(interface {
			GetAccountInfo(ctx context.Context) (*debrid.AccountInfo, error)
		})
		if !ok {
			return nil, fmt.Errorf("provider %q has no account info", providerSettings.Provider)
		}
		return infoClient, nil
	}

	switch strings.ToLower(req.Provider) {
	case "realdebrid":
		// Test Real-Debrid by getting user info
		apiReq, err := http.NewRequest(http.MethodGet, "https://api.real-debrid.com/rest/1.0/user", nil)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to create request: %v", err),
			})
			return
		}
		apiReq.Header.Set("Authorization", fmt.Sprintf("Bearer %s", req.APIKey))
		apiReq.Header.Set("User-Agent", "mediastorm/1.0")
		apiReq.Header.Set("Accept", "application/json")

		resp, err := apiusage.Do(client, "Real-Debrid", "Credential validation", apiReq)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid API key",
			})
			return
		}

		if resp.StatusCode >= 400 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))),
			})
			return
		}

		var user struct {
			Username string `json:"username"`
			Email    string `json:"email"`
			Type     string `json:"type"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "Real-Debrid API is reachable",
			})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", user.Username, user.Type),
		})

	case "torbox":
		// Test Torbox by getting user info
		apiReq, err := http.NewRequest(http.MethodGet, "https://api.torbox.app/v1/api/user/me", nil)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to create request: %v", err),
			})
			return
		}
		apiReq.Header.Set("Authorization", fmt.Sprintf("Bearer %s", req.APIKey))

		resp, err := apiusage.Do(client, "TorBox", "Credential validation", apiReq)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, 2048))
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to read response: %v", err),
			})
			return
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			errorMessage := "Invalid API key"
			if strings.Contains(strings.ToLower(string(body)), "error code: 1010") {
				errorMessage = "TorBox request blocked by Cloudflare (error code 1010)"
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   errorMessage,
			})
			return
		}

		var result struct {
			Success bool `json:"success"`
			Data    struct {
				Email string `json:"email"`
				Plan  int    `json:"plan"`
			} `json:"data"`
			Detail string `json:"detail"`
		}
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&result); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "TorBox API is reachable",
			})
			return
		}

		if !result.Success {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   result.Detail,
			})
			return
		}

		planNames := map[int]string{0: "Free", 1: "Essential", 2: "Pro", 3: "Standard"}
		planName := planNames[result.Data.Plan]
		if planName == "" {
			planName = fmt.Sprintf("Plan %d", result.Data.Plan)
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", result.Data.Email, planName),
		})

	case "debridlink":
		infoClient, err := providerClient()
		var info *debrid.AccountInfo
		if err == nil {
			info, err = infoClient.GetAccountInfo(r.Context())
		}
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": fmt.Sprintf("Connected as %s (premium: %t)", info.Username, info.PremiumActive)})

	case "alldebrid":
		// Test AllDebrid by getting user info
		apiReq, err := http.NewRequest(http.MethodGet, "https://api.alldebrid.com/v4/user?agent=mediastorm", nil)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Failed to create request: %v", err),
			})
			return
		}
		apiReq.Header.Set("Authorization", fmt.Sprintf("Bearer %s", req.APIKey))

		resp, err := apiusage.Do(client, "AllDebrid", "Credential validation", apiReq)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Connection failed: %v", err),
			})
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid API key",
			})
			return
		}

		var adResult struct {
			Status string `json:"status"`
			Data   struct {
				User struct {
					Username  string `json:"username"`
					Email     string `json:"email"`
					IsPremium bool   `json:"isPremium"`
				} `json:"user"`
			} `json:"data"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&adResult); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "AllDebrid API is reachable",
			})
			return
		}

		if adResult.Status != "success" {
			errMsg := "Unknown error"
			if adResult.Error != nil {
				errMsg = adResult.Error.Message
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   errMsg,
			})
			return
		}

		accountType := "Free"
		if adResult.Data.User.IsPremium {
			accountType = "Premium"
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", adResult.Data.User.Username, accountType),
		})

	case "premiumize":
		infoClient, err := providerClient()
		var info *debrid.AccountInfo
		if err == nil {
			info, err = infoClient.GetAccountInfo(r.Context())
		}
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   err.Error(),
			})
			return
		}

		accountType := "Free"
		if info.PremiumActive {
			accountType = "Premium"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as customer %s (%s)", info.Username, accountType),
		})

	case "torrin":
		infoClient, err := providerClient()
		var info *debrid.AccountInfo
		if err == nil {
			info, err = infoClient.GetAccountInfo(r.Context())
		}
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   err.Error(),
			})
			return
		}

		accountType := "Free"
		if info.PremiumActive {
			accountType = "Premium"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Connected as %s (%s)", info.Username, accountType),
		})

	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Unknown provider: %s", req.Provider),
		})
	}
}

// ToolsPage serves the tools page
func (h *AdminUIHandler) ToolsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	usersList := h.getScopedUsers(isAdmin, accountID)

	currentPath := basePath + "/tools"
	if strings.HasSuffix(r.URL.Path, "/tasks") {
		currentPath = basePath + "/tasks"
	} else if strings.HasSuffix(r.URL.Path, "/integrations") {
		currentPath = basePath + "/integrations"
	}

	data := AdminPageData{
		CurrentPath:    currentPath,
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.toolsTemplate == nil {
		http.Error(w, "Tools template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.toolsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Tools template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) HiddenItemsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)
	hiddenItems, err := h.scopedHiddenItems(usersList)
	if err != nil {
		log.Printf("[admin-ui] hidden items page load failed: %v", err)
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/hidden-items",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     len(usersList) == 0,
		HiddenItems:    hiddenItems,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	if h.hiddenItemsTemplate == nil {
		http.Error(w, "Hidden items template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.hiddenItemsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Hidden items template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

type adminHiddenItem struct {
	models.HiddenItem
	UserID      string `json:"userId"`
	ProfileName string `json:"profileName,omitempty"`
}

func (h *AdminUIHandler) GetHiddenItems(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(mux.Vars(r)["userID"]), "all") {
		h.getAllHiddenItems(w, r)
		return
	}
	profileID, ok := h.requireAdminProfileAccess(w, r)
	if !ok {
		return
	}
	if h.hiddenItemsService == nil {
		jsonError(w, "hidden items service unavailable", http.StatusServiceUnavailable)
		return
	}
	items, err := h.hiddenItemsService.List(profileID)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	response := make([]adminHiddenItem, 0, len(items))
	for _, item := range items {
		response = append(response, adminHiddenItem{
			HiddenItem:  item,
			UserID:      profileID,
			ProfileName: h.profileName(profileID),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (h *AdminUIHandler) getAllHiddenItems(w http.ResponseWriter, r *http.Request) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if h.hiddenItemsService == nil {
		jsonError(w, "hidden items service unavailable", http.StatusServiceUnavailable)
		return
	}
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)
	response, err := h.scopedHiddenItems(usersList)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (h *AdminUIHandler) scopedHiddenItems(usersList []models.User) ([]adminHiddenItem, error) {
	if h.hiddenItemsService == nil {
		return nil, errors.New("hidden items service unavailable")
	}
	response := make([]adminHiddenItem, 0)
	for _, user := range usersList {
		items, err := h.hiddenItemsService.List(user.ID)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			response = append(response, adminHiddenItem{
				HiddenItem:  item,
				UserID:      user.ID,
				ProfileName: user.Name,
			})
		}
	}
	sort.Slice(response, func(i, j int) bool {
		if response[i].HiddenAt.Equal(response[j].HiddenAt) {
			return response[i].ProfileName < response[j].ProfileName
		}
		return response[i].HiddenAt.After(response[j].HiddenAt)
	})
	return response, nil
}

func (h *AdminUIHandler) UnhideHiddenItem(w http.ResponseWriter, r *http.Request) {
	profileID, ok := h.requireAdminProfileAccess(w, r)
	if !ok {
		return
	}
	if h.hiddenItemsService == nil {
		jsonError(w, "hidden items service unavailable", http.StatusServiceUnavailable)
		return
	}
	vars := mux.Vars(r)
	removed, err := h.hiddenItemsService.Unhide(profileID, vars["mediaType"], vars["id"])
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !removed {
		jsonError(w, "hidden item not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *AdminUIHandler) requireAdminProfileAccess(w http.ResponseWriter, r *http.Request) (string, bool) {
	session := adminSessionFromContext(r.Context())
	if session == nil {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return "", false
	}
	profileID := strings.TrimSpace(mux.Vars(r)["userID"])
	if profileID == "" {
		jsonError(w, "profile id is required", http.StatusBadRequest)
		return "", false
	}
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	if !isAdmin && !h.profileBelongsToAccount(profileID, accountID) {
		jsonError(w, "profile not found", http.StatusNotFound)
		return "", false
	}
	return profileID, true
}

func (h *AdminUIHandler) profileName(profileID string) string {
	if h.usersService == nil {
		return ""
	}
	for _, user := range h.usersService.List() {
		if user.ID == profileID {
			return user.Name
		}
	}
	return ""
}

func (h *AdminUIHandler) ShareLinksPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/share-links",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.shareLinksTemplate == nil {
		http.Error(w, "Share links template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.shareLinksTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Share links template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) ResolvedNZBsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/resolved-nzbs",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.resolvedNZBTemplate == nil {
		http.Error(w, "Resolved NZBs template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.resolvedNZBTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Resolved NZBs template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) BadStreamsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/tools/bad-streams",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.badStreamsTemplate == nil {
		http.Error(w, "Bad Streams template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.badStreamsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Bad Streams template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) ListResolvedNZBs(w http.ResponseWriter, r *http.Request) {
	if h.resolvedNZBService == nil {
		http.Error(w, `{"error":"resolved NZB service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	perPage, _ := strconv.Atoi(r.URL.Query().Get("perPage"))
	result, err := h.resolvedNZBService.ListResolvedNZBs(r.Context(), r.URL.Query().Get("q"), page, perPage)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (h *AdminUIHandler) DeleteResolvedNZB(w http.ResponseWriter, r *http.Request) {
	if h.resolvedNZBService == nil {
		http.Error(w, `{"error":"resolved NZB service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	key := mux.Vars(r)["key"]
	if strings.TrimSpace(key) == "" {
		http.Error(w, `{"error":"key is required"}`, http.StatusBadRequest)
		return
	}
	if err := h.resolvedNZBService.DeleteResolvedNZB(r.Context(), key); err != nil {
		status := http.StatusInternalServerError
		if os.IsNotExist(err) {
			status = http.StatusNotFound
		}
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
}

// PrequeuePage serves the active prequeues viewer page
func (h *AdminUIHandler) PrequeuePage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	data := AdminPageData{
		CurrentPath:    basePath + "/prequeue",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.prequeueTemplate == nil {
		http.Error(w, "Prequeue template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.prequeueTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Prequeue template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// RecordingsPage serves the recordings management page.
func (h *AdminUIHandler) RecordingsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/recordings",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.recordingsTemplate == nil {
		http.Error(w, "Recordings template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.recordingsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Recordings template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// SearchPage serves the search test page
func (h *AdminUIHandler) SearchPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	if !isAdmin {
		// Non-master accounts only see their own live sources and never any
		// credentials: the page embeds these settings into its HTML.
		settings = config.FilterLiveSettingsForAccount(settings, accountID)
		redactSettings(&settings)
	}

	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/search",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.searchTemplate == nil {
		http.Error(w, "Search template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.searchTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Search template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// PlaybackPage serves the web playback page.
func (h *AdminUIHandler) PlaybackPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}
	if !isAdmin {
		// Non-master accounts only see their own live sources and never any
		// credentials: the page embeds these settings into its HTML.
		settings = config.FilterLiveSettingsForAccount(settings, accountID)
		redactSettings(&settings)
	}

	usersList := h.getScopedUsers(isAdmin, accountID)

	data := AdminPageData{
		CurrentPath:    basePath + "/playback",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Users:          usersList,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     !isAdmin && len(usersList) == 0,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.playbackTemplate == nil {
		http.Error(w, "Playback template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.playbackTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Playback template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// DownloadSTRM emits a tokenized .strm file for external players.
func (h *AdminUIHandler) DownloadSTRM(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		http.Error(w, "session token unavailable", http.StatusUnauthorized)
		return
	}
	if h.sessionsService != nil {
		if _, err := h.sessionsService.Validate(cookie.Value); err != nil {
			http.Error(w, "invalid session", http.StatusUnauthorized)
			return
		}
	}

	sourcePath := strings.TrimSpace(r.URL.Query().Get("path"))
	if sourcePath == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}

	q := make(url.Values)
	q.Set("path", sourcePath)
	q.Set("token", cookie.Value)
	q.Set("transmux", "false")
	if profileID := strings.TrimSpace(r.URL.Query().Get("profileId")); profileID != "" {
		q.Set("profileId", profileID)
	}
	if profileName := strings.TrimSpace(r.URL.Query().Get("profileName")); profileName != "" {
		q.Set("profileName", profileName)
	}

	filename := sanitizeSTRMFilename(r.URL.Query().Get("title"))
	if filename == "" {
		filename = "mediastorm"
	}
	displayName := filename
	if filepath.Ext(displayName) == "" {
		if ext := mediaExtensionFromPath(sourcePath); ext != "" {
			displayName += ext
		} else {
			displayName += ".mkv"
		}
	}

	baseURL := strings.TrimRight(h.absoluteRequestURL(r, h.serverBasePath), "/")
	streamURL := baseURL + "/api/video/stream/" + url.PathEscape(displayName) + "?" + q.Encode()

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "m3u") {
		w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.m3u"`, filename))
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1,%s\n%s\n", filename, streamURL)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.strm"`, filename))
	_, _ = w.Write([]byte(streamURL + "\n"))
}

func (h *AdminUIHandler) absoluteRequestURL(r *http.Request, path string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); forwarded != "" {
		scheme = strings.Split(forwarded, ",")[0]
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return scheme + "://" + host + path
}

func sanitizeSTRMFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	replacer := strings.NewReplacer(
		"/", "-",
		"\\", "-",
		":", "-",
		"*", "",
		"?", "",
		`"`, "",
		"<", "",
		">", "",
		"|", "-",
	)
	name = replacer.Replace(name)
	name = strings.Join(strings.Fields(name), " ")
	if len(name) > 120 {
		name = strings.TrimSpace(name[:120])
	}
	return name
}

func mediaExtensionFromPath(sourcePath string) string {
	candidates := []string{sourcePath}
	if parsed, err := url.Parse(sourcePath); err == nil && parsed.Path != "" {
		candidates = append(candidates, parsed.Path)
	}
	for _, candidate := range candidates {
		ext := strings.ToLower(filepath.Ext(strings.TrimSpace(candidate)))
		switch ext {
		case ".mkv", ".mp4", ".m4v", ".avi", ".webm", ".mov", ".ts", ".m2ts", ".mts":
			return ext
		}
	}
	return ""
}

// AccountsPage serves the account management page
func (h *AdminUIHandler) AccountsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	// Households, invitations and remote access share one template; the path
	// picks which section renders.
	currentPath := basePath + "/accounts"
	switch {
	case strings.HasSuffix(r.URL.Path, "/invitations"):
		currentPath = basePath + "/invitations"
	case strings.HasSuffix(r.URL.Path, "/remote-access"):
		currentPath = basePath + "/remote-access"
	}

	data := AdminPageData{
		CurrentPath:    currentPath,
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.accountsTemplate == nil {
		http.Error(w, "Accounts template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.accountsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Accounts template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// LibraryPage serves the local media library management page.
func (h *AdminUIHandler) LibraryPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/library",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.libraryTemplate == nil {
		http.Error(w, "Library template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.libraryTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Library template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *AdminUIHandler) requireLocalMediaAdmin(w http.ResponseWriter, r *http.Request) bool {
	session := adminSessionFromContext(r.Context())
	if session == nil || !session.IsMaster {
		http.Error(w, "Admin access required", http.StatusForbidden)
		return false
	}
	if h.localMediaService == nil {
		http.Error(w, "Local media service unavailable", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (h *AdminUIHandler) ListLocalMediaLibraries(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	libraries, err := h.localMediaService.ListLibraries(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if libraries == nil {
		libraries = []models.LocalMediaLibrary{}
	}
	for i := range libraries {
		libraries[i].SourceType = models.MediaSourceLocal
		libraries[i].SourceName = "Local"
	}
	if h.remoteMediaService != nil {
		remoteLibraries, remoteErr := h.remoteMediaService.ListLibraries(r.Context())
		if remoteErr != nil {
			http.Error(w, remoteErr.Error(), http.StatusInternalServerError)
			return
		}
		for _, remote := range remoteLibraries {
			libraries = append(libraries, models.LocalMediaLibrary{ID: remote.ID, Name: remote.Name, Type: remote.Type, CreatedAt: remote.CreatedAt, UpdatedAt: remote.UpdatedAt, LastScanStartedAt: remote.LastSyncStartedAt, LastScanFinishedAt: remote.LastSyncFinishedAt, LastScanStatus: remote.LastSyncStatus, LastScanError: remote.LastSyncError, LastScanDiscovered: remote.LastSyncTotal, LastScanTotal: remote.LastSyncTotal, LastScanMatched: remote.LastSyncTotal, SourceType: remote.Provider, SourceName: strings.Title(remote.Provider), SourceServerName: remote.ServerName})
		}
	}
	if h.libraryAccessService != nil {
		policies, accessErr := h.libraryAccessService.List(r.Context())
		if accessErr != nil {
			http.Error(w, accessErr.Error(), http.StatusInternalServerError)
			return
		}
		for i := range libraries {
			policy, exists := policies[libraries[i].ID]
			if !exists {
				policy = models.LibraryAccessPolicy{LibraryID: libraries[i].ID, AccessMode: models.LibraryAccessModeRestricted, AllowedAccountIDs: []string{}, AllowedProfileIDs: []string{}}
			}
			libraries[i].Access = &policy
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(libraries)
}

func (h *AdminUIHandler) CreateLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	var input struct {
		models.LocalMediaLibraryCreateInput
		Provider          string `json:"provider"`
		AccountID         string `json:"accountId"`
		ServerID          string `json:"serverId"`
		ServerName        string `json:"serverName"`
		ServerURL         string `json:"serverUrl"`
		ExternalLibraryID string `json:"externalLibraryId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if input.Provider != "" && input.Provider != models.MediaSourceLocal {
		if h.remoteMediaService == nil {
			http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
			return
		}
		library, err := h.remoteMediaService.CreateLibrary(r.Context(), models.RemoteMediaLibraryCreateInput{Name: input.Name, Type: input.Type, Provider: input.Provider, AccountID: input.AccountID, ServerID: input.ServerID, ServerName: input.ServerName, ServerURL: input.ServerURL, ExternalLibraryID: input.ExternalLibraryID})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if h.libraryAccessService != nil {
			// New libraries default to open access so they appear in the app
			// immediately; admins can tighten via the access modal.
			if err := h.libraryAccessService.Set(r.Context(), models.LibraryAccessPolicy{LibraryID: library.ID, AccessMode: models.LibraryAccessModeAll}); err != nil {
				_ = h.remoteMediaService.DeleteLibrary(r.Context(), library.ID)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(library)
		return
	}
	library, err := h.localMediaService.CreateLibrary(r.Context(), input.LocalMediaLibraryCreateInput)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if h.libraryAccessService != nil {
		// New libraries default to open access so they appear in the app
		// immediately; admins can tighten via the access modal.
		if err := h.libraryAccessService.Set(r.Context(), models.LibraryAccessPolicy{LibraryID: library.ID, AccessMode: models.LibraryAccessModeAll}); err != nil {
			_ = h.localMediaService.DeleteLibrary(r.Context(), library.ID)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(library)
}

func (h *AdminUIHandler) SetLibraryAccess(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.libraryAccessService == nil {
		http.Error(w, "library access service unavailable", http.StatusServiceUnavailable)
		return
	}
	libraryID := strings.TrimSpace(mux.Vars(r)["libraryID"])
	exists := false
	if library, _ := h.localMediaService.GetLibrary(r.Context(), libraryID); library != nil {
		exists = true
	}
	if !exists && h.remoteMediaService != nil {
		if library, _ := h.remoteMediaService.GetLibrary(r.Context(), libraryID); library != nil {
			exists = true
		}
	}
	if !exists {
		http.Error(w, "library not found", http.StatusNotFound)
		return
	}
	var policy models.LibraryAccessPolicy
	if err := json.NewDecoder(r.Body).Decode(&policy); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	policy.LibraryID = libraryID
	if err := h.libraryAccessService.Set(r.Context(), policy); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	saved, err := h.libraryAccessService.Get(r.Context(), libraryID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(saved)
}

func (h *AdminUIHandler) UpdateLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	var input models.LocalMediaLibraryCreateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	library, err := h.localMediaService.UpdateLibrary(r.Context(), id, input)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, localmedia.ErrLibraryScanning) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(library)
}

func (h *AdminUIHandler) DeleteLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	if h.remoteMediaService != nil {
		if remote, _ := h.remoteMediaService.GetLibrary(r.Context(), id); remote != nil {
			if err := h.remoteMediaService.DeleteLibrary(r.Context(), id); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err := h.localMediaService.DeleteLibrary(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *AdminUIHandler) ScanLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	if h.remoteMediaService != nil {
		if remote, _ := h.remoteMediaService.GetLibrary(r.Context(), id); remote != nil {
			count, err := h.remoteMediaService.Sync(r.Context(), id)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]int{"discovered": count, "matched": count})
			return
		}
	}
	summary, err := h.localMediaService.StartScan(r.Context(), id)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, localmedia.ErrLibraryScanning) {
			status = http.StatusConflict
		}
		if errors.Is(err, localmedia.ErrLibraryNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// Async local scans return Accepted so the admin UI is not blocked; poll libraries for progress.
	if summary.Async {
		w.WriteHeader(http.StatusAccepted)
	}
	_ = json.NewEncoder(w).Encode(summary)
}

func (h *AdminUIHandler) ListLocalMediaItems(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("offset")))
	listQuery := models.LocalMediaItemListQuery{
		Filter:         r.URL.Query().Get("filter"),
		Sort:           r.URL.Query().Get("sort"),
		Dir:            r.URL.Query().Get("dir"),
		Query:          r.URL.Query().Get("query"),
		Limit:          limit,
		Offset:         offset,
		IncludeMissing: true,
	}
	var items *models.LocalMediaItemListResult
	var err error
	if h.remoteMediaService != nil {
		if remoteLibrary, remoteErr := h.remoteMediaService.GetLibrary(r.Context(), id); remoteErr != nil {
			err = remoteErr
		} else if remoteLibrary != nil {
			groups, remoteErr := h.remoteMediaService.ListGroups(r.Context(), id, models.LocalMediaItemListQuery{Limit: 200, IncludeMissing: true})
			if remoteErr != nil {
				err = remoteErr
			} else {
				flat := []models.LocalMediaItem{}
				for _, group := range groups.Groups {
					flat = append(flat, group.Items...)
					for _, season := range group.Seasons {
						for _, episode := range season.Episodes {
							flat = append(flat, episode.Items...)
						}
					}
				}
				items = &models.LocalMediaItemListResult{Items: flat, Total: len(flat), Limit: 200}
			}
		}
	}
	if items == nil && err == nil {
		items, err = h.localMediaService.ListItems(r.Context(), id, listQuery)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if items == nil {
		items = &models.LocalMediaItemListResult{Items: []models.LocalMediaItem{}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}

func (h *AdminUIHandler) ListLocalMediaGroups(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("offset")))
	listQuery := models.LocalMediaItemListQuery{
		Filter:         r.URL.Query().Get("filter"),
		Sort:           r.URL.Query().Get("sort"),
		Dir:            r.URL.Query().Get("dir"),
		Query:          r.URL.Query().Get("query"),
		Limit:          limit,
		Offset:         offset,
		IncludeMissing: true,
		// Cards mode returns lightweight group summaries (no items/seasons, no live
		// metadata enrichment) for fast shelf rendering in the web player.
		IncludeCards: strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include")), "cards"),
	}
	var groups *models.LocalMediaGroupListResult
	var err error
	if h.remoteMediaService != nil {
		if remoteLibrary, remoteErr := h.remoteMediaService.GetLibrary(r.Context(), id); remoteErr != nil {
			err = remoteErr
		} else if remoteLibrary != nil {
			groups, err = h.remoteMediaService.ListGroups(r.Context(), id, listQuery)
		}
	}
	if groups == nil && err == nil {
		groups, err = h.localMediaService.ListGroups(r.Context(), id, listQuery)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if groups == nil {
		groups = &models.LocalMediaGroupListResult{Groups: []models.LocalMediaItemGroup{}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(groups)
}

// GetRemoteMediaArtwork serves Plex/Jellyfin artwork under the admin/account
// cookie-authenticated route. The regular /api artwork route uses app session
// authentication and is not accessible to an admin page's plain <img> tag.
func (h *AdminUIHandler) GetRemoteMediaArtwork(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.NotFound(w, r)
		return
	}
	resp, err := h.remoteMediaService.OpenArtwork(
		r.Context(),
		strings.TrimSpace(mux.Vars(r)["itemID"]),
		strings.TrimSpace(mux.Vars(r)["kind"]),
	)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	remotemedia.CopyArtwork(w, resp)
}

func (h *AdminUIHandler) DiscoverRemoteMediaLibraries(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
		return
	}
	libraries, err := h.remoteMediaService.Discover(r.Context(), r.URL.Query().Get("provider"), r.URL.Query().Get("accountId"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(libraries)
}

func (h *AdminUIHandler) DiscoverRemoteMediaServers(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("provider")), models.MediaSourcePlex) {
		http.Error(w, "server discovery is only available for Plex", http.StatusBadRequest)
		return
	}
	servers, err := h.remoteMediaService.DiscoverPlexServers(r.URL.Query().Get("accountId"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(servers)
}

func (h *AdminUIHandler) VerifyRemoteMediaServer(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
		return
	}
	var input struct {
		Provider  string `json:"provider"`
		AccountID string `json:"accountId"`
		ServerID  string `json:"serverId"`
		ServerURL string `json:"serverUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(input.Provider), models.MediaSourcePlex) {
		http.Error(w, "server verification is only available for Plex", http.StatusBadRequest)
		return
	}
	verified, err := h.remoteMediaService.VerifyPlexServer(r.Context(), input.AccountID, input.ServerID, input.ServerURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(verified)
}

func (h *AdminUIHandler) SearchLocalMediaMetadata(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	mediaType := strings.TrimSpace(r.URL.Query().Get("mediaType"))
	results, err := h.localMediaService.SearchMetadata(r.Context(), query, mediaType)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if results == nil {
		results = []models.SearchResult{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(results)
}

func (h *AdminUIHandler) BrowseLocalMediaDirectories(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	listing, err := h.localMediaService.BrowseDirectories(r.URL.Query().Get("path"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(listing)
}

func (h *AdminUIHandler) UpdateLocalMediaItemMatch(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	itemID := mux.Vars(r)["itemID"]
	var input models.LocalMediaMatchInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	item, err := h.localMediaService.UpdateItemMatch(r.Context(), itemID, input)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(item)
}

func (h *AdminUIHandler) DeleteLocalMediaItem(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	itemID := mux.Vars(r)["itemID"]
	if err := h.localMediaService.DeleteItem(r.Context(), itemID); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, localmedia.ErrItemNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// KidsSettingsPage serves the kids profile settings page
func (h *AdminUIHandler) KidsSettingsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	// Verify the profile ID exists and belongs to the account (for non-admin)
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		http.Redirect(w, r, basePath+"/accounts", http.StatusFound)
		return
	}

	// Non-admin users can only configure their own account's profiles
	if !isAdmin && !h.profileBelongsToAccount(profileID, accountID) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, err := mgr.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/kids-settings",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.kidsSettingsTemplate == nil {
		http.Error(w, "Kids settings template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.kidsSettingsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Kids settings template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// BackupPage serves the backup management page
func (h *AdminUIHandler) BackupPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	// Backup page is only for admins
	if !isAdmin {
		http.Redirect(w, r, basePath, http.StatusFound)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/backup",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.backupTemplate == nil {
		http.Error(w, "Backup template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.backupTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Backup template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// ConnectionsPage serves the connections dashboard page
func (h *AdminUIHandler) ConnectionsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	if !isAdmin {
		http.Redirect(w, r, basePath, http.StatusFound)
		return
	}

	mgr := config.NewManager(h.settingsPath)
	settings, _ := mgr.Load()

	data := AdminPageData{
		CurrentPath:    basePath + "/connections",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		Settings:       settings,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.connectionsTemplate == nil {
		http.Error(w, "Connections template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.connectionsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Connections template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// CalendarPage serves the schedule page.
func (h *AdminUIHandler) CalendarPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)
	usersList := h.getScopedUsers(isAdmin, accountID)
	noProfiles := !isAdmin && len(usersList) == 0

	// Load global settings to get MDBList shelves for the calendar sources panel
	mgr := config.NewManager(h.settingsPath)
	settings, _ := mgr.Load()

	data := AdminPageData{
		CurrentPath:    basePath + "/schedule",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Users:          usersList,
		Settings:       settings,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
		NoProfiles:     noProfiles,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.calendarTemplate == nil {
		http.Error(w, "Calendar template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.calendarTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Schedule template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// GetCalendarData returns calendar data for a user as JSON.
// Query params: user (userID), tz (timezone), days (int), source (filter).
func (h *AdminUIHandler) GetCalendarData(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("user"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "user query parameter required"})
		return
	}

	if h.calendarService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "calendar service not available"})
		return
	}

	// Parse timezone
	tzName := strings.TrimSpace(r.URL.Query().Get("tz"))
	loc := time.UTC
	if tzName != "" {
		parsed, err := time.LoadLocation(tzName)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid timezone: " + tzName})
			return
		}
		loc = parsed
	}

	// Parse days
	days := 30
	if daysStr := r.URL.Query().Get("days"); daysStr != "" {
		if parsed, err := strconv.Atoi(daysStr); err == nil && parsed > 0 {
			days = parsed
		}
	}
	if days > 90 {
		days = 90
	}

	// Parse source filter
	sourceFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))

	cached := h.calendarService.Get(userID)
	if cached == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(models.CalendarResponse{
			Items:      []models.CalendarItem{},
			Total:      0,
			Timezone:   loc.String(),
			Days:       days,
			RecentDays: calendar.RecentDaysWindow,
		})
		return
	}

	nowInTZ := time.Now().In(loc)
	todayStart := time.Date(nowInTZ.Year(), nowInTZ.Month(), nowInTZ.Day(), 0, 0, 0, 0, loc)
	recentStart := todayStart.AddDate(0, 0, -calendar.RecentDaysWindow)
	cutoff := todayStart.AddDate(0, 0, days)

	var result []models.CalendarItem
	for _, item := range cached.Items {
		if sourceFilter != "" && item.Source != sourceFilter {
			continue
		}
		// Build full air datetime using air time + timezone when available.
		// This prevents premature filtering of episodes that air later in the day
		// and ensures correct date display when converting across timezones.
		airDT := calendar.ParseAirDateTime(item.AirDate, item.AirTime, item.AirTimezone)
		airInTZ := airDT.In(loc)
		airDateInTZ := time.Date(airInTZ.Year(), airInTZ.Month(), airInTZ.Day(), 0, 0, 0, 0, loc)
		if airDateInTZ.Before(recentStart) || airDateInTZ.After(cutoff) {
			continue
		}
		adjusted := item
		adjusted.AirDate = airInTZ.Format("2006-01-02")
		if item.AirTime != "" {
			adjusted.AirTime = airInTZ.Format("15:04")
			adjusted.AirTimezone = loc.String()
		}
		result = append(result, adjusted)
	}
	if result == nil {
		result = []models.CalendarItem{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(models.CalendarResponse{
		Items:       result,
		Total:       len(result),
		Timezone:    loc.String(),
		Days:        days,
		RecentDays:  calendar.RecentDaysWindow,
		RefreshedAt: cached.RefreshedAt.Format(time.RFC3339),
	})
}

// PlexCreatePIN creates a new Plex OAuth PIN
func (h *AdminUIHandler) PlexCreatePIN(w http.ResponseWriter, r *http.Request) {
	if h.plexClient == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Plex client not initialized",
		})
		return
	}

	pin, err := h.plexClient.CreatePIN()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id":      pin.ID,
		"code":    pin.Code,
		"authUrl": h.plexClient.GetAuthURL(pin.Code),
	})
}

// PlexCheckPIN checks the status of a Plex OAuth PIN
func (h *AdminUIHandler) PlexCheckPIN(w http.ResponseWriter, r *http.Request) {
	if h.plexClient == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Plex client not initialized",
		})
		return
	}

	// Get PIN ID from URL path
	path := r.URL.Path
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "PIN ID required",
		})
		return
	}

	pinIDStr := parts[len(parts)-1]
	pinID, err := strconv.Atoi(pinIDStr)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid PIN ID",
		})
		return
	}

	pin, err := h.plexClient.CheckPIN(pinID)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if pin.AuthToken != "" {
		// Authentication successful, also get user info
		userInfo, _ := h.plexClient.GetUserInfo(pin.AuthToken)

		// Save auth token to settings for persistence
		_ = h.configManager.Update(func(settings *config.Settings) error {
			settings.Plex.AuthToken = pin.AuthToken
			if userInfo != nil {
				settings.Plex.Username = userInfo.Username
			}
			return nil
		})

		response := map[string]interface{}{
			"authenticated": true,
			"authToken":     pin.AuthToken,
		}
		if userInfo != nil {
			response["username"] = userInfo.Username
			response["email"] = userInfo.Email
		}
		json.NewEncoder(w).Encode(response)
	} else {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authenticated": false,
			"pending":       true,
		})
	}
}

// PlexGetStatus returns the current Plex connection status
func (h *AdminUIHandler) PlexGetStatus(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
		return
	}

	response := map[string]interface{}{
		"connected": settings.Plex.AuthToken != "",
		"username":  settings.Plex.Username,
	}

	// If we have a token, verify it's still valid
	if settings.Plex.AuthToken != "" && h.plexClient != nil {
		userInfo, err := h.plexClient.GetUserInfo(settings.Plex.AuthToken)
		if err != nil {
			// Token is invalid, clear it (unless it was replaced meanwhile)
			invalid := settings.Plex.AuthToken
			settings.Plex.AuthToken = ""
			settings.Plex.Username = ""
			_ = h.configManager.Update(func(cur *config.Settings) error {
				if cur.Plex.AuthToken != invalid {
					return config.ErrNoChange
				}
				cur.Plex.AuthToken = ""
				cur.Plex.Username = ""
				return nil
			})
			response["connected"] = false
			response["username"] = ""
		} else if userInfo != nil {
			response["username"] = userInfo.Username
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// PlexDisconnect removes the saved Plex auth token
func (h *AdminUIHandler) PlexDisconnect(w http.ResponseWriter, r *http.Request) {
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Plex.AuthToken = ""
		settings.Plex.Username = ""

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// PlexGetWatchlist retrieves the user's Plex watchlist
func (h *AdminUIHandler) PlexGetWatchlist(w http.ResponseWriter, r *http.Request) {
	if h.plexClient == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Plex client not initialized",
		})
		return
	}

	// Try header first, fall back to stored token
	authToken := r.Header.Get("X-Plex-Token")
	if authToken == "" {
		settings, err := h.configManager.Load()
		if err == nil && settings.Plex.AuthToken != "" {
			authToken = settings.Plex.AuthToken
		}
	}
	if authToken == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Not connected to Plex",
		})
		return
	}

	items, err := h.plexClient.GetWatchlist(authToken)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	// Convert to a normalized format with external IDs
	normalizedItems := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		// Try to get external IDs from item details
		externalIDs, _ := h.plexClient.GetItemDetails(authToken, item.RatingKey)
		if externalIDs == nil {
			externalIDs = plex.ParseGUID(item.GUID)
		}

		normalizedItems = append(normalizedItems, map[string]interface{}{
			"ratingKey":   item.RatingKey,
			"title":       item.Title,
			"type":        plex.NormalizeMediaType(item.Type),
			"year":        item.Year,
			"posterUrl":   plex.GetPosterURL(item.Thumb, authToken),
			"backdropUrl": plex.GetPosterURL(item.Art, authToken),
			"externalIds": externalIDs,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items": normalizedItems,
		"count": len(normalizedItems),
	})
}

// PlexImportWatchlist imports selected items to mediastorm watchlist
func (h *AdminUIHandler) PlexImportWatchlist(w http.ResponseWriter, r *http.Request) {
	if h.watchlistService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Watchlist service not initialized",
		})
		return
	}

	var req struct {
		ProfileID string `json:"profileId"`
		Items     []struct {
			RatingKey   string            `json:"ratingKey"`
			Title       string            `json:"title"`
			MediaType   string            `json:"type"`
			Year        int               `json:"year"`
			PosterURL   string            `json:"posterUrl"`
			BackdropURL string            `json:"backdropUrl"`
			ExternalIDs map[string]string `json:"externalIds"`
		} `json:"items"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if req.ProfileID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Profile ID required",
		})
		return
	}

	if len(req.Items) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "No items to import",
		})
		return
	}

	successCount := 0
	errorCount := 0
	var errors []string

	ctx := r.Context()

	for _, item := range req.Items {
		metadata := itemMetadata{}
		if h.metadataService != nil {
			metadata = h.fetchMetadataForItem(ctx, item.MediaType, item.Title, item.Year, item.ExternalIDs)
		}
		externalIDs := mergeImportedWatchlistIDs(item.ExternalIDs, metadata.ExternalIDs)
		if externalIDs == nil {
			externalIDs = make(map[string]string)
		}
		externalIDs["plex"] = item.RatingKey
		name := item.Title
		if metadata.Name != "" {
			name = metadata.Name
		}

		input := models.WatchlistUpsert{
			ID:              item.RatingKey,
			MediaType:       item.MediaType,
			Name:            name,
			Overview:        metadata.Overview,
			Year:            item.Year,
			PosterURL:       item.PosterURL,
			BackdropURL:     item.BackdropURL,
			ExternalIDs:     externalIDs,
			Status:          metadata.Status,
			LifecycleStatus: metadata.LifecycleStatus,
		}
		if input.PosterURL == "" {
			input.PosterURL = metadata.PosterURL
		}
		if input.BackdropURL == "" {
			input.BackdropURL = metadata.BackdropURL
		}

		_, err := h.watchlistService.AddOrUpdate(req.ProfileID, input)
		if err != nil {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: %v", item.Title, err))
		} else {
			successCount++
		}
	}

	w.Header().Set("Content-Type", "application/json")
	response := map[string]interface{}{
		"success":    errorCount == 0,
		"imported":   successCount,
		"failed":     errorCount,
		"totalItems": len(req.Items),
	}
	if len(errors) > 0 {
		response["errors"] = errors
	}
	json.NewEncoder(w).Encode(response)
}

// itemMetadata holds metadata fetched for watchlist import
type itemMetadata struct {
	Name            string
	Overview        string
	PosterURL       string
	BackdropURL     string
	Status          string
	LifecycleStatus string
	ExternalIDs     map[string]string
}

// fetchMetadataForItem fetches overview and artwork for a watchlist item from metadata service
func (h *AdminUIHandler) fetchMetadataForItem(ctx context.Context, mediaType, name string, year int, externalIDs map[string]string) itemMetadata {
	if h.metadataService == nil {
		return itemMetadata{}
	}

	// Parse external IDs
	var tmdbID, tvdbID int64
	var imdbID string
	if id, ok := externalIDs["tmdb"]; ok && id != "" {
		if parsed, err := strconv.ParseInt(id, 10, 64); err == nil {
			tmdbID = parsed
		}
	}
	if id, ok := externalIDs["tvdb"]; ok && id != "" {
		if parsed, err := strconv.ParseInt(id, 10, 64); err == nil {
			tvdbID = parsed
		}
	}
	if id, ok := externalIDs["imdb"]; ok && id != "" {
		imdbID = id
	}

	var result itemMetadata

	switch strings.ToLower(mediaType) {
	case "movie":
		query := models.MovieDetailsQuery{
			Name:   name,
			Year:   year,
			IMDBID: imdbID,
			TMDBID: tmdbID,
			TVDBID: tvdbID,
		}
		if title, err := h.metadataService.MovieDetails(ctx, query); err == nil && title != nil {
			result.Name = title.Name
			result.Overview = title.Overview
			result.Status = title.Status
			result.LifecycleStatus = title.LifecycleStatus
			result.ExternalIDs = importedTitleExternalIDs(title)
			if title.Poster != nil {
				result.PosterURL = title.Poster.URL
			}
			if title.Backdrop != nil {
				result.BackdropURL = title.Backdrop.URL
			}
		}
	case "series", "show", "tv":
		query := models.SeriesDetailsQuery{
			Name:   name,
			Year:   year,
			TMDBID: tmdbID,
			TVDBID: tvdbID,
		}
		if title, err := h.metadataService.SeriesInfo(ctx, query); err == nil && title != nil {
			result.Name = title.Name
			result.Overview = title.Overview
			result.Status = title.Status
			result.LifecycleStatus = title.LifecycleStatus
			result.ExternalIDs = importedTitleExternalIDs(title)
			if title.Poster != nil {
				result.PosterURL = title.Poster.URL
			}
			if title.Backdrop != nil {
				result.BackdropURL = title.Backdrop.URL
			}
		}
	}

	return result
}

func importedTitleExternalIDs(title *models.Title) map[string]string {
	if title == nil {
		return nil
	}
	ids := make(map[string]string, 3)
	if title.TMDBID > 0 {
		ids["tmdb"] = strconv.FormatInt(title.TMDBID, 10)
	}
	if title.TVDBID > 0 {
		ids["tvdb"] = strconv.FormatInt(title.TVDBID, 10)
	}
	if strings.TrimSpace(title.IMDBID) != "" {
		ids["imdb"] = strings.TrimSpace(title.IMDBID)
	}
	return ids
}

func mergeImportedWatchlistIDs(base, resolved map[string]string) map[string]string {
	ids := make(map[string]string, len(base)+len(resolved))
	for key, value := range base {
		if value = strings.TrimSpace(value); value != "" {
			ids[strings.ToLower(strings.TrimSpace(key))] = value
		}
	}
	for key, value := range resolved {
		if value = strings.TrimSpace(value); value != "" {
			ids[strings.ToLower(strings.TrimSpace(key))] = value
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return ids
}

// fetchOverviewForItem fetches the overview/description for a watchlist item from metadata service
func (h *AdminUIHandler) fetchOverviewForItem(ctx context.Context, mediaType, name string, year int, externalIDs map[string]string) string {
	return h.fetchMetadataForItem(ctx, mediaType, name, year, externalIDs).Overview
}

// --- Trakt Integration Handlers ---

// ensureValidTraktToken checks if the Trakt access token is valid and refreshes it if needed.
// Returns the valid access token or an error. Also updates client credentials.
func (h *AdminUIHandler) ensureValidTraktToken() (string, error) {
	settings, err := h.configManager.Load()
	if err != nil {
		return "", fmt.Errorf("failed to load settings: %w", err)
	}

	if settings.Trakt.AccessToken == "" {
		return "", fmt.Errorf("not connected to Trakt")
	}

	// Always update client with current credentials
	h.traktClient.UpdateCredentials(settings.Trakt.ClientID, settings.Trakt.ClientSecret)

	// Check if token is expired or will expire within 1 hour
	if settings.Trakt.ExpiresAt > 0 {
		expiresIn := settings.Trakt.ExpiresAt - time.Now().Unix()
		if expiresIn < 3600 { // Less than 1 hour remaining
			// Need to refresh the token
			if settings.Trakt.RefreshToken == "" {
				return "", fmt.Errorf("token expired and no refresh token available")
			}

			token, err := h.traktClient.RefreshAccessToken(settings.Trakt.RefreshToken)
			if err != nil {
				return "", fmt.Errorf("failed to refresh token: %w", err)
			}

			// Update settings with new tokens
			if err := h.configManager.Update(func(cur *config.Settings) error {
				cur.Trakt.AccessToken = token.AccessToken
				cur.Trakt.RefreshToken = token.RefreshToken
				cur.Trakt.ExpiresAt = token.CreatedAt + int64(token.ExpiresIn)
				return nil
			}); err != nil {
				return "", fmt.Errorf("failed to save refreshed token: %w", err)
			}

			return token.AccessToken, nil
		}
	}

	return settings.Trakt.AccessToken, nil
}

// TraktGetStatus returns the current Trakt connection status
func (h *AdminUIHandler) TraktGetStatus(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
		return
	}

	response := map[string]interface{}{
		"hasCredentials":    settings.Trakt.ClientID != "",
		"connected":         settings.Trakt.AccessToken != "",
		"username":          settings.Trakt.Username,
		"scrobblingEnabled": settings.Trakt.ScrobblingEnabled,
	}

	// Check if token is expired
	if settings.Trakt.AccessToken != "" && settings.Trakt.ExpiresAt > 0 {
		response["expiresAt"] = settings.Trakt.ExpiresAt
		response["expired"] = time.Now().Unix() > settings.Trakt.ExpiresAt
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// TraktSaveCredentials saves Trakt API credentials to settings
func (h *AdminUIHandler) TraktSaveCredentials(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Trakt.ClientID = req.ClientID
		settings.Trakt.ClientSecret = req.ClientSecret

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	// Update the trakt client with new credentials
	h.traktClient.UpdateCredentials(req.ClientID, req.ClientSecret)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// TraktStartAuth initiates the Trakt device code OAuth flow
func (h *AdminUIHandler) TraktStartAuth(w http.ResponseWriter, r *http.Request) {
	settings, err := h.configManager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
		return
	}

	if settings.Trakt.ClientID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Trakt credentials not configured. Please save your Client ID first.",
		})
		return
	}

	// Update client with current credentials
	h.traktClient.UpdateCredentials(settings.Trakt.ClientID, settings.Trakt.ClientSecret)

	deviceCode, err := h.traktClient.GetDeviceCode()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"deviceCode":      deviceCode.DeviceCode,
		"userCode":        deviceCode.UserCode,
		"verificationUrl": deviceCode.VerificationURL,
		"expiresIn":       deviceCode.ExpiresIn,
		"interval":        deviceCode.Interval,
	})
}

// TraktCheckAuth polls for Trakt OAuth token
func (h *AdminUIHandler) TraktCheckAuth(w http.ResponseWriter, r *http.Request) {
	// Get device code from URL path
	path := r.URL.Path
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Device code required",
		})
		return
	}

	deviceCode := parts[len(parts)-1]
	if deviceCode == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Device code required",
		})
		return
	}

	token, err := h.traktClient.PollForToken(deviceCode)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if token == nil {
		// Still pending
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authenticated": false,
			"pending":       true,
		})
		return
	}

	// Get user profile
	profile, profileErr := h.traktClient.GetUserProfile(token.AccessToken)

	// Token received, save to settings
	var username string
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		settings.Trakt.AccessToken = token.AccessToken
		settings.Trakt.RefreshToken = token.RefreshToken
		settings.Trakt.ExpiresAt = token.CreatedAt + int64(token.ExpiresIn)
		if profileErr == nil && profile != nil {
			settings.Trakt.Username = profile.Username
		}
		username = settings.Trakt.Username

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save token: " + err.Error(),
		})
	}) {
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"authenticated": true,
		"username":      username,
	})
}

// TraktDisconnect removes Trakt OAuth tokens from settings
func (h *AdminUIHandler) TraktDisconnect(w http.ResponseWriter, r *http.Request) {
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Trakt.AccessToken = ""
		settings.Trakt.RefreshToken = ""
		settings.Trakt.ExpiresAt = 0
		settings.Trakt.Username = ""

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// TraktSetScrobbling enables or disables Trakt scrobbling
func (h *AdminUIHandler) TraktSetScrobbling(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.Trakt.ScrobblingEnabled = req.Enabled

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":           true,
		"scrobblingEnabled": req.Enabled,
	})
}

// TraktGetWatchlist retrieves the user's Trakt watchlist
func (h *AdminUIHandler) TraktGetWatchlist(w http.ResponseWriter, r *http.Request) {
	accessToken, err := h.ensureValidTraktToken()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	items, err := h.traktClient.GetAllWatchlist(accessToken)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	// Convert to normalized format
	normalizedItems := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		normalized := map[string]interface{}{
			"type":     trakt.NormalizeMediaType(item.Type),
			"listedAt": item.ListedAt,
		}

		if item.Movie != nil {
			normalized["title"] = item.Movie.Title
			normalized["year"] = item.Movie.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Movie.IDs)
		} else if item.Show != nil {
			normalized["title"] = item.Show.Title
			normalized["year"] = item.Show.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Show.IDs)
		}

		normalizedItems = append(normalizedItems, normalized)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items": normalizedItems,
		"count": len(normalizedItems),
	})
}

// normalizeTraktHistoryItems converts Trakt history items to normalized format
func (h *AdminUIHandler) normalizeTraktHistoryItems(items []trakt.HistoryItem) []map[string]interface{} {
	normalizedItems := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		normalized := map[string]interface{}{
			"id":        item.ID,
			"type":      trakt.NormalizeMediaType(item.Type),
			"watchedAt": item.WatchedAt,
			"action":    item.Action,
		}

		if item.Movie != nil {
			normalized["title"] = item.Movie.Title
			normalized["year"] = item.Movie.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Movie.IDs)
		} else if item.Episode != nil && item.Show != nil {
			normalized["title"] = fmt.Sprintf("%s - S%02dE%02d - %s", item.Show.Title, item.Episode.Season, item.Episode.Number, item.Episode.Title)
			normalized["seriesTitle"] = item.Show.Title
			normalized["episodeTitle"] = item.Episode.Title
			normalized["season"] = item.Episode.Season
			normalized["episode"] = item.Episode.Number
			normalized["year"] = item.Show.Year
			normalized["externalIds"] = trakt.IDsToMap(item.Show.IDs)
			normalized["episodeIds"] = trakt.IDsToMap(item.Episode.IDs)
		}

		normalizedItems = append(normalizedItems, normalized)
	}
	return normalizedItems
}

// TraktGetHistory retrieves the user's Trakt watch history
func (h *AdminUIHandler) TraktGetHistory(w http.ResponseWriter, r *http.Request) {
	accessToken, err := h.ensureValidTraktToken()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	// Check if all items requested
	if r.URL.Query().Get("all") == "true" {
		items, err := h.traktClient.GetAllWatchHistory(accessToken)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": err.Error(),
			})
			return
		}

		normalizedItems := h.normalizeTraktHistoryItems(items)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"items":      normalizedItems,
			"count":      len(normalizedItems),
			"totalCount": len(normalizedItems),
		})
		return
	}

	// Parse pagination params
	page := 1
	limit := 100
	if p := r.URL.Query().Get("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}

	items, totalCount, err := h.traktClient.GetWatchHistory(accessToken, page, limit, "")
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	normalizedItems := h.normalizeTraktHistoryItems(items)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items":      normalizedItems,
		"count":      len(normalizedItems),
		"totalCount": totalCount,
		"page":       page,
		"limit":      limit,
	})
}

// TraktImportWatchlist imports selected Trakt watchlist items to mediastorm watchlist
func (h *AdminUIHandler) TraktImportWatchlist(w http.ResponseWriter, r *http.Request) {
	if h.watchlistService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Watchlist service not initialized",
		})
		return
	}

	var req struct {
		ProfileID string `json:"profileId"`
		Items     []struct {
			Title       string            `json:"title"`
			MediaType   string            `json:"type"`
			Year        int               `json:"year"`
			ExternalIDs map[string]string `json:"externalIds"`
		} `json:"items"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if req.ProfileID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Profile ID required",
		})
		return
	}

	if len(req.Items) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "No items to import",
		})
		return
	}

	successCount := 0
	errorCount := 0
	var errors []string

	ctx := r.Context()

	for _, item := range req.Items {
		// Fetch metadata (overview and artwork) from metadata service if available
		var metadata itemMetadata
		if h.metadataService != nil {
			metadata = h.fetchMetadataForItem(ctx, item.MediaType, item.Title, item.Year, item.ExternalIDs)
		}
		externalIDs := mergeImportedWatchlistIDs(item.ExternalIDs, metadata.ExternalIDs)
		itemID := ""
		for _, key := range []string{"tmdb", "imdb", "tvdb", "trakt"} {
			if value := strings.TrimSpace(externalIDs[key]); value != "" {
				itemID = value
				break
			}
		}
		if itemID == "" {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: no valid ID found", item.Title))
			continue
		}
		name := item.Title
		if metadata.Name != "" {
			name = metadata.Name
		}

		input := models.WatchlistUpsert{
			ID:              itemID,
			MediaType:       item.MediaType,
			Name:            name,
			Overview:        metadata.Overview,
			Year:            item.Year,
			PosterURL:       metadata.PosterURL,
			BackdropURL:     metadata.BackdropURL,
			ExternalIDs:     externalIDs,
			Status:          metadata.Status,
			LifecycleStatus: metadata.LifecycleStatus,
		}

		_, err := h.watchlistService.AddOrUpdate(req.ProfileID, input)
		if err != nil {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: %v", item.Title, err))
		} else {
			successCount++
		}
	}

	w.Header().Set("Content-Type", "application/json")
	response := map[string]interface{}{
		"success":    errorCount == 0,
		"imported":   successCount,
		"failed":     errorCount,
		"totalItems": len(req.Items),
	}
	if len(errors) > 0 {
		response["errors"] = errors
	}
	json.NewEncoder(w).Encode(response)
}

// TraktImportHistory imports Trakt watch history to local history
func (h *AdminUIHandler) TraktImportHistory(w http.ResponseWriter, r *http.Request) {
	if h.historyService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "History service not initialized",
		})
		return
	}

	var req struct {
		ProfileID string `json:"profileId"`
		Items     []struct {
			ID           int64             `json:"id"`
			Title        string            `json:"title"`
			MediaType    string            `json:"type"`
			Year         int               `json:"year"`
			WatchedAt    time.Time         `json:"watchedAt"`
			ExternalIDs  map[string]string `json:"externalIds"`
			SeriesTitle  string            `json:"seriesTitle,omitempty"`
			EpisodeTitle string            `json:"episodeTitle,omitempty"`
			Season       int               `json:"season,omitempty"`
			Episode      int               `json:"episode,omitempty"`
		} `json:"items"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if req.ProfileID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Profile ID required",
		})
		return
	}

	if len(req.Items) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "No items to import",
		})
		return
	}

	successCount := 0
	errorCount := 0
	var errors []string
	var historyUpdates []models.WatchHistoryUpdate

	watched := true
	for _, item := range req.Items {
		var itemID string
		var seriesID string

		if item.MediaType == "movie" {
			// For movies, use TMDB > IMDB > TVDB
			if tmdbID, ok := item.ExternalIDs["tmdb"]; ok && tmdbID != "" {
				itemID = tmdbID
			} else if imdbID, ok := item.ExternalIDs["imdb"]; ok && imdbID != "" {
				itemID = imdbID
			} else if tvdbID, ok := item.ExternalIDs["tvdb"]; ok && tvdbID != "" {
				itemID = tvdbID
			}
		} else if item.MediaType == "episode" {
			// For episodes, construct composite ID like tmdb:tv:SHOWID:s01e02 (lowercase for consistency)
			if tmdbID, ok := item.ExternalIDs["tmdb"]; ok && tmdbID != "" {
				seriesID = fmt.Sprintf("tmdb:tv:%s", tmdbID)
				itemID = fmt.Sprintf("tmdb:tv:%s:s%02de%02d", tmdbID, item.Season, item.Episode)
			} else if tvdbID, ok := item.ExternalIDs["tvdb"]; ok && tvdbID != "" {
				seriesID = fmt.Sprintf("tvdb:series:%s", tvdbID)
				itemID = fmt.Sprintf("tvdb:series:%s:s%02de%02d", tvdbID, item.Season, item.Episode)
			} else if imdbID, ok := item.ExternalIDs["imdb"]; ok && imdbID != "" {
				seriesID = fmt.Sprintf("imdb:%s", imdbID)
				itemID = fmt.Sprintf("imdb:%s:s%02de%02d", imdbID, item.Season, item.Episode)
			}
		}

		if itemID == "" {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: no valid ID found", item.Title))
			continue
		}

		historyItem := models.WatchHistoryUpdate{
			MediaType:   item.MediaType,
			ItemID:      itemID,
			Watched:     &watched,
			WatchedAt:   item.WatchedAt,
			ExternalIDs: item.ExternalIDs,
		}

		// For movies, set the name
		if item.MediaType == "movie" {
			historyItem.Name = item.Title
			historyItem.Year = item.Year
		} else if item.MediaType == "episode" {
			// For episodes, set series and episode info
			historyItem.SeriesID = seriesID
			historyItem.SeriesName = item.SeriesTitle
			historyItem.Name = item.EpisodeTitle
			historyItem.SeasonNumber = item.Season
			historyItem.EpisodeNumber = item.Episode
			historyItem.Year = item.Year
		}

		historyUpdates = append(historyUpdates, historyItem)
	}

	// Use ImportWatchHistory (no scrobble) to avoid creating duplicate watch events
	// on Trakt when importing items that already came from Trakt.
	imported, err := h.historyService.ImportWatchHistory(req.ProfileID, historyUpdates)
	if err != nil {
		errorCount = len(historyUpdates)
		errors = append(errors, err.Error())
	} else {
		successCount = imported
	}

	w.Header().Set("Content-Type", "application/json")
	response := map[string]interface{}{
		"success":    errorCount == 0,
		"imported":   successCount,
		"failed":     errorCount,
		"totalItems": len(req.Items),
	}
	if len(errors) > 0 {
		response["errors"] = errors
	}
	json.NewEncoder(w).Encode(response)
}

// PlexImportHistory imports Plex watch history to local history
func (h *AdminUIHandler) PlexImportHistory(w http.ResponseWriter, r *http.Request) {
	if h.historyService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "History service not initialized",
		})
		return
	}

	var req struct {
		ProfileID string `json:"profileId"`
		Items     []struct {
			RatingKey   string            `json:"ratingKey"`
			Title       string            `json:"title"`
			MediaType   string            `json:"type"`
			Year        int               `json:"year"`
			ViewedAt    int64             `json:"viewedAt"`
			ExternalIDs map[string]string `json:"externalIds"`
			SeriesTitle string            `json:"seriesTitle,omitempty"`
			Season      int               `json:"season,omitempty"`
			Episode     int               `json:"episode,omitempty"`
		} `json:"items"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if req.ProfileID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Profile ID required",
		})
		return
	}

	if len(req.Items) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "No items to import",
		})
		return
	}

	successCount := 0
	errorCount := 0
	var errors []string
	var historyUpdates []models.WatchHistoryUpdate

	watched := true
	for _, item := range req.Items {
		var itemID string
		var seriesID string

		if item.MediaType == "movie" {
			// For movies, use TMDB > IMDB > TVDB > Plex
			if tmdbID, ok := item.ExternalIDs["tmdb"]; ok && tmdbID != "" {
				itemID = tmdbID
			} else if imdbID, ok := item.ExternalIDs["imdb"]; ok && imdbID != "" {
				itemID = imdbID
			} else if tvdbID, ok := item.ExternalIDs["tvdb"]; ok && tvdbID != "" {
				itemID = tvdbID
			} else if item.RatingKey != "" {
				itemID = "plex:" + item.RatingKey
			}
		} else if item.MediaType == "episode" {
			// For episodes, construct composite ID like tmdb:tv:SHOWID:s01e02 (lowercase for consistency)
			if tmdbID, ok := item.ExternalIDs["tmdb"]; ok && tmdbID != "" {
				seriesID = fmt.Sprintf("tmdb:tv:%s", tmdbID)
				itemID = fmt.Sprintf("tmdb:tv:%s:s%02de%02d", tmdbID, item.Season, item.Episode)
			} else if tvdbID, ok := item.ExternalIDs["tvdb"]; ok && tvdbID != "" {
				seriesID = fmt.Sprintf("tvdb:series:%s", tvdbID)
				itemID = fmt.Sprintf("tvdb:series:%s:s%02de%02d", tvdbID, item.Season, item.Episode)
			} else if imdbID, ok := item.ExternalIDs["imdb"]; ok && imdbID != "" {
				seriesID = fmt.Sprintf("imdb:%s", imdbID)
				itemID = fmt.Sprintf("imdb:%s:s%02de%02d", imdbID, item.Season, item.Episode)
			} else if item.RatingKey != "" {
				seriesID = "plex:series:" + item.RatingKey
				itemID = fmt.Sprintf("plex:series:%s:s%02de%02d", item.RatingKey, item.Season, item.Episode)
			}
		}

		if itemID == "" {
			errorCount++
			errors = append(errors, fmt.Sprintf("%s: no valid ID found", item.Title))
			continue
		}

		// Convert Unix timestamp to time.Time
		watchedAt := time.Unix(item.ViewedAt, 0)

		historyItem := models.WatchHistoryUpdate{
			MediaType:   item.MediaType,
			ItemID:      itemID,
			Watched:     &watched,
			WatchedAt:   watchedAt,
			ExternalIDs: item.ExternalIDs,
		}

		// For movies, set the name
		if item.MediaType == "movie" {
			historyItem.Name = item.Title
			historyItem.Year = item.Year
		} else if item.MediaType == "episode" {
			// For episodes, set series and episode info
			historyItem.SeriesID = seriesID
			historyItem.SeriesName = item.SeriesTitle
			historyItem.Name = item.Title
			historyItem.SeasonNumber = item.Season
			historyItem.EpisodeNumber = item.Episode
			historyItem.Year = item.Year
		}

		historyUpdates = append(historyUpdates, historyItem)
	}

	// Use ImportWatchHistory (no scrobble) to avoid creating duplicate watch events
	// when importing from an external source.
	imported, err := h.historyService.ImportWatchHistory(req.ProfileID, historyUpdates)
	if err != nil {
		errorCount = len(historyUpdates)
		errors = append(errors, err.Error())
	} else {
		successCount = imported
	}

	w.Header().Set("Content-Type", "application/json")
	plexResponse := map[string]interface{}{
		"success":    errorCount == 0,
		"imported":   successCount,
		"failed":     errorCount,
		"totalItems": len(req.Items),
	}
	if len(errors) > 0 {
		plexResponse["errors"] = errors
	}
	json.NewEncoder(w).Encode(plexResponse)
}

// --- Performance monitoring ---

var processStartTime = time.Now()

// cpuTracker computes process CPU % using getrusage deltas.
type cpuTracker struct {
	mu       sync.Mutex
	lastTime time.Time
	lastUser time.Duration
	lastSys  time.Duration
}

var perfCPUTracker = &cpuTracker{}

func (c *cpuTracker) sample() float64 {
	userTime, sysTime, err := processCPUTimes()
	if err != nil {
		return 0
	}
	now := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.lastTime.IsZero() {
		c.lastTime = now
		c.lastUser = userTime
		c.lastSys = sysTime
		return 0
	}

	wall := now.Sub(c.lastTime)
	if wall <= 0 {
		return 0
	}

	cpuDelta := (userTime - c.lastUser) + (sysTime - c.lastSys)
	pct := float64(cpuDelta) / float64(wall) * 100.0

	c.lastTime = now
	c.lastUser = userTime
	c.lastSys = sysTime

	return pct
}

// PerformanceMetrics is the JSON payload for the performance page.
type PerformanceMetrics struct {
	CPUPercent    float64 `json:"cpuPercent"`
	NumCPU        int     `json:"numCPU"`
	NumCgoCall    int64   `json:"numCgoCall"`
	HeapAlloc     uint64  `json:"heapAlloc"`
	HeapSys       uint64  `json:"heapSys"`
	HeapInuse     uint64  `json:"heapInuse"`
	HeapIdle      uint64  `json:"heapIdle"`
	HeapReleased  uint64  `json:"heapReleased"`
	HeapObjects   uint64  `json:"heapObjects"`
	StackInuse    uint64  `json:"stackInuse"`
	StackSys      uint64  `json:"stackSys"`
	MSpanInuse    uint64  `json:"mSpanInuse"`
	MCacheInuse   uint64  `json:"mCacheInuse"`
	Sys           uint64  `json:"sys"`
	TotalAlloc    uint64  `json:"totalAlloc"`
	NumGC         uint32  `json:"numGC"`
	LastGC        uint64  `json:"lastGC"`
	PauseTotalNs  uint64  `json:"pauseTotalNs"`
	LastPauseNs   uint64  `json:"lastPauseNs"`
	GCCPUFraction float64 `json:"gcCPUFraction"`
	NextGC        uint64  `json:"nextGC"`
	Goroutines    int     `json:"goroutines"`
	UptimeSeconds float64 `json:"uptimeSeconds"`
	GoVersion     string  `json:"goVersion"`
	GOOS          string  `json:"goos"`
	GOARCH        string  `json:"goarch"`
	OpenFDs       int     `json:"openFDs"`
}

func buildPerformanceMetrics() PerformanceMetrics {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	lastPause := uint64(0)
	if m.NumGC > 0 {
		lastPause = m.PauseNs[(m.NumGC+255)%256]
	}

	return PerformanceMetrics{
		CPUPercent:    perfCPUTracker.sample(),
		NumCPU:        runtime.NumCPU(),
		NumCgoCall:    runtime.NumCgoCall(),
		HeapAlloc:     m.HeapAlloc,
		HeapSys:       m.HeapSys,
		HeapInuse:     m.HeapInuse,
		HeapIdle:      m.HeapIdle,
		HeapReleased:  m.HeapReleased,
		HeapObjects:   m.HeapObjects,
		StackInuse:    m.StackInuse,
		StackSys:      m.StackSys,
		MSpanInuse:    m.MSpanInuse,
		MCacheInuse:   m.MCacheInuse,
		Sys:           m.Sys,
		TotalAlloc:    m.TotalAlloc,
		NumGC:         m.NumGC,
		LastGC:        m.LastGC,
		PauseTotalNs:  m.PauseTotalNs,
		LastPauseNs:   lastPause,
		GCCPUFraction: m.GCCPUFraction,
		NextGC:        m.NextGC,
		Goroutines:    runtime.NumGoroutine(),
		UptimeSeconds: time.Since(processStartTime).Seconds(),
		GoVersion:     runtime.Version(),
		GOOS:          runtime.GOOS,
		GOARCH:        runtime.GOARCH,
		OpenFDs:       countOpenFDs(),
	}
}

// PerformancePage serves the performance admin page.
func (h *AdminUIHandler) PerformancePage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	if !isAdmin {
		http.Redirect(w, r, basePath, http.StatusFound)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/performance",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.performanceTemplate == nil {
		http.Error(w, "Performance template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.performanceTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Performance template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// GetPerformanceMetrics returns a single JSON snapshot of performance metrics.
func (h *AdminUIHandler) GetPerformanceMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(buildPerformanceMetrics())
}

// GetPerformanceSSE streams performance metrics via Server-Sent Events every 3 seconds.
func (h *AdminUIHandler) GetPerformanceSSE(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"Streaming not supported"}`, http.StatusInternalServerError)
		return
	}

	// Send initial snapshot immediately
	data, err := json.Marshal(buildPerformanceMetrics())
	if err == nil {
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			data, err := json.Marshal(buildPerformanceMetrics())
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// LogsPage serves the logs admin page.
func (h *AdminUIHandler) LogsPage(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, basePath, username := h.getPageRoleInfo(r)

	if !isAdmin {
		http.Redirect(w, r, basePath, http.StatusFound)
		return
	}

	data := AdminPageData{
		CurrentPath:    basePath + "/logs",
		BasePath:       basePath,
		ServerBasePath: h.serverBasePath,
		IsAdmin:        isAdmin,
		AccountID:      accountID,
		Username:       username,
		Version:        GetBackendVersion(),
		BuildID:        GetBackendBuildID(),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if h.logsTemplate == nil {
		http.Error(w, "Logs template not loaded", http.StatusInternalServerError)
		return
	}
	if err := h.logsTemplate.ExecuteTemplate(w, "base", data); err != nil {
		fmt.Printf("Logs template error: %v\n", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// GetLogs returns combined backend/frontend log entries.
func (h *AdminUIHandler) GetLogs(w http.ResponseWriter, r *http.Request) {
	isAdmin, _, _, _ := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if h.logsHandler == nil {
		http.Error(w, "Logs handler not configured", http.StatusInternalServerError)
		return
	}

	linesCount := 500
	if l := r.URL.Query().Get("lines"); l != "" {
		if val, err := strconv.Atoi(l); err == nil && val > 0 {
			linesCount = val
		}
	}
	if linesCount > 5000 {
		linesCount = 5000
	}

	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if source == "" {
		source = "all"
	}
	clientID := strings.TrimSpace(r.URL.Query().Get("clientId"))

	entries, err := h.logsHandler.ReadCombinedLogEntries(linesCount, source, clientID)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to read logs: %v", err), http.StatusInternalServerError)
		return
	}

	frontendClients := []frontendLogSummary(nil)
	frontendClients, _ = h.logsHandler.ListFrontendLogSummaries()
	if h.clientsService != nil {
		clients := h.clientsService.List()
		users := []models.User(nil)
		if h.usersService != nil {
			users = h.usersService.List()
		}
		frontendClients = enrichFrontendLogSummaries(frontendClients, clients, users)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"source":          source,
		"clientId":        clientID,
		"entries":         entries,
		"frontendClients": frontendClients,
	})
}

func enrichFrontendLogSummaries(summaries []frontendLogSummary, clients []models.Client, users []models.User) []frontendLogSummary {
	clientsByID := make(map[string]models.Client, len(clients))
	for _, client := range clients {
		existing, ok := clientsByID[client.ID]
		if !ok || client.LastSeenAt.After(existing.LastSeenAt) {
			clientsByID[client.ID] = client
		}
	}
	profileNamesByID := make(map[string]string, len(users))
	for _, user := range users {
		profileNamesByID[user.ID] = user.Name
	}

	for i := range summaries {
		client, ok := clientsByID[summaries[i].ClientID]
		if !ok {
			continue
		}
		summaries[i].Name = client.Name
		summaries[i].DeviceName = client.DeviceName
		if client.DeviceType != "" {
			summaries[i].DeviceType = client.DeviceType
		}
		if client.OS != "" {
			summaries[i].OS = client.OS
		}
		if client.AppVersion != "" {
			summaries[i].AppVersion = client.AppVersion
		}
		summaries[i].ProfileName = profileNamesByID[client.UserID]
		lastSeenAt := client.LastSeenAt
		summaries[i].LastSeenAt = &lastSeenAt
	}
	return summaries
}

func (h *AdminUIHandler) SubmitLogsPackage(w http.ResponseWriter, r *http.Request) {
	isAdmin, _, _, _ := h.getPageRoleInfo(r)
	if !isAdmin {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.logsHandler == nil {
		http.Error(w, "Logs handler not configured", http.StatusInternalServerError)
		return
	}

	var req struct {
		ClientID string `json:"clientId"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(io.LimitReader(r.Body, maxUploadSize)).Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("invalid payload: %v", err), http.StatusBadRequest)
			return
		}
	}

	url, err := h.logsHandler.SubmitStoredLogsPackage(req.ClientID)
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to submit logs package: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"url": url})
}
