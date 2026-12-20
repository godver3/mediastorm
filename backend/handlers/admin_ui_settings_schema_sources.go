package handlers

var settingsSchemaStreaming = map[string]interface{}{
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
}

var settingsSchemaDebridProviders = map[string]interface{}{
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
}

var settingsSchemaUsenet = map[string]interface{}{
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
}

var settingsSchemaUsenetStealth = map[string]interface{}{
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
}

var settingsSchemaUsenetPool = map[string]interface{}{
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
}

var settingsSchemaUsenetEngines = map[string]interface{}{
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
}

var settingsSchemaIndexers = map[string]interface{}{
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
		"stealthAutoCategories": map[string]interface{}{"type": "boolean", "label": "Auto categories", "description": "Only with stealth routing on and no Categories set above. Scope searches to the indexer's top-level categories for the media type like Radarr/Sonarr, instead of an uncategorised search. They come from the indexer's caps, so localised ones such as 5100 \"TV - DE\" are included; until those are known the standard Newznab category (movies 2000 / TV 5000) is used. Fetches caps even with Caps handshake off. The first search after a start or an edit waits up to 3 s for them.", "order": 10, "group": "stealth"},
		"stealthCapsHandshake":  map[string]interface{}{"type": "boolean", "label": "Caps handshake", "description": "Only with stealth routing on. Occasionally fetch the indexer's capabilities (t=caps) through the proxy, like a real Prowlarr. Throttled to once per indexer every few hours (sooner, from 30 minutes up, while Auto categories wait for a first answer); best-effort and never fails a search.", "order": 11, "group": "stealth"},
	},
}

var settingsSchemaTorrentScrapers = map[string]interface{}{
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
}

// Person-only section rendered by settings.html; values live on the profile
// record (the apps read them there), saved through the profile endpoints.
var settingsSchemaPersonSharing = map[string]interface{}{
	"label":       "Sharing & Privacy",
	"icon":        "users",
	"group":       "experience",
	"order":       50,
	"custom":      true,
	"profileOnly": true,
	"fields":      map[string]interface{}{},
}
