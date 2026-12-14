package handlers

import ()

var settingsSchemaServer = map[string]interface{}{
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
}

var settingsSchemaSecurity = map[string]interface{}{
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
}

var settingsSchemaNetwork = map[string]interface{}{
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
}

var settingsSchemaCache = map[string]interface{}{
	"label":  "Cache",
	"icon":   "database",
	"group":  "services",
	"order":  99,
	"hidden": true,
	"fields": map[string]interface{}{
		"directory":        map[string]interface{}{"type": "text", "label": "Directory", "description": "Cache directory path"},
		"metadataTtlHours": map[string]interface{}{"type": "number", "label": "Metadata TTL (hours)", "description": "Metadata cache duration"},
	},
}

var settingsSchemaImport = map[string]interface{}{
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
}

var settingsSchemaTransmux = map[string]interface{}{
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
}
