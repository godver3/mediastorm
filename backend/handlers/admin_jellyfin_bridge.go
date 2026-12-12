package handlers

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinweb"
)

// JellyfinBridgeStatus is the bridge listener's state.
type JellyfinBridgeStatus struct {
	Running  bool   `json:"running"`
	Port     int    `json:"port,omitempty"`
	ServerID string `json:"serverId,omitempty"`
	Error    string `json:"error,omitempty"`
}

// JellyfinBridgeController starts and stops the bridge.
type JellyfinBridgeController interface {
	Apply(config.JellyfinBridgeSettings) error
	Status() JellyfinBridgeStatus
}

// JellyfinBridgeAdmin serves the Jellyfin Bridge section of the Integrations
// page: its settings and whether it runs. Saving applies at once.
type JellyfinBridgeAdmin struct {
	cfg  *config.Manager
	ctrl JellyfinBridgeController
	web  WebClientUpdater // nil: no automatic jellyfin-web updates
	// testBaseURL overrides the address the self-test dials (tests only).
	testBaseURL string
}

func NewJellyfinBridgeAdmin(cfg *config.Manager, ctrl JellyfinBridgeController) *JellyfinBridgeAdmin {
	return &JellyfinBridgeAdmin{cfg: cfg, ctrl: ctrl}
}

// WebClientUpdater keeps the automatically updated jellyfin-web copy
// (jellyfinweb.Updater).
type WebClientUpdater interface {
	Dir() string
	Status() jellyfinweb.Status
	// Start begins an update in the background unless one is running.
	Start(timeout time.Duration)
}

// SetWebClientUpdater enables the automatic jellyfin-web updates.
func (a *JellyfinBridgeAdmin) SetWebClientUpdater(u WebClientUpdater) { a.web = u }

// maxJellyfinReleaseVersions caps the version list (mediastorm's search
// returns at most 50 results).
const maxJellyfinReleaseVersions = 50

// jellyfinBridgeFields describes the settings form, in display order.
var jellyfinBridgeFields = []map[string]any{
	{"key": "port", "type": "number", "group": "Connection", "label": "Port", "description": "Listener port (default: 8096, the standard Jellyfin port)."},
	{"key": "host", "type": "text", "group": "Connection", "label": "Host", "description": "Bind address (leave empty to bind all interfaces)."},
	{"key": "serverName", "type": "text", "group": "Connection", "label": "Server Name", "description": "Name shown in Jellyfin apps."},
	{"key": "udpDiscovery", "type": "boolean", "group": "Connection", "label": "LAN Discovery", "description": "Answer Jellyfin server discovery broadcasts on UDP port 7359."},
	{"key": "trustedProxies", "type": "tags", "group": "Connection", "label": "Trusted Proxies", "description": "Reverse proxy addresses or CIDRs (e.g. 172.18.0.0/16) whose X-Forwarded-For header is trusted for per-client login limits, comma-separated. Loopback is always trusted."},
	{"key": "baseUrl", "type": "text", "group": "Connection", "label": "Base URL", "placeholder": "/jellyfin", "description": "Path prefix for a reverse proxy that serves the bridge under a subpath without removing it (e.g. https://example.com/jellyfin). Jellyfin apps then connect to that address including the prefix; the bridge keeps answering without it as well. Leave empty when the bridge has an address of its own."},
	{"key": "showUserList", "type": "boolean", "group": "Sign-in", "warning": true, "label": "Show Profile List", "description": "Security warning: think this through before turning it on. Lists every profile as account/profile (e.g. \"household/Anna\") on the Jellyfin sign-in screen to anyone who can reach the bridge port, so the account login names are public and only the password is left to guess. Use it only on a LAN or behind a VPN with people you trust, never when the port is reachable from the internet. Off, users type account/profile (or the profile name) or use Quick Connect."},
	{"key": "allowPinLogin", "type": "boolean", "group": "Sign-in", "label": "Allow PIN Login", "description": "Accept a profile's PIN alone as the Jellyfin password. Weaker than the account password: a 4-digit PIN is easy to guess. With Enforce Profile PINs on and this off, PIN-locked profiles sign in with the account password followed by the PIN."},
	{"key": "quickConnect", "type": "boolean", "group": "Sign-in", "label": "Quick Connect", "description": "Let a signed-in user approve another device (e.g. a TV) by entering the code it shows, instead of typing the password on the TV."},
	{"key": "webClientAutoUpdate", "type": "boolean", "group": "Web Client", "label": "Download and Update Automatically", "description": "Download the official jellyfin-web build (Jellyfin's signed jellyfin-web package from repo.jellyfin.org) into the cache, check for a new release daily and serve it at /web. Only " + strconv.Itoa(jellyfinweb.SupportedMajor) + ".x releases are taken, the version the bridge is tested with. Replaces Web Client Directory while on."},
	{"key": "webClientDir", "type": "text", "group": "Web Client", "label": "Web Client Directory", "placeholder": defaultJellyfinWebDir, "description": "Folder containing a jellyfin-web build (with index.html), as seen from inside the mediastorm container. Leave empty for " + defaultJellyfinWebDir + "."},
	{"key": "playbackInfoWaitSeconds", "type": "number", "group": "Playback", "label": "Resolve Wait (seconds)", "description": "How long to wait for stream resolution before answering the client (default: 20)."},
	{"key": "releaseVersions", "type": "number", "group": "Playback", "label": "Release Versions", "min": 0, "max": maxJellyfinReleaseVersions, "description": "How many of mediastorm's top-ranked releases movies and episodes offer as versions to pick from, in ranking order (default: 15). 0 removes the version choice; the Auto version is played as before."},
	{"key": "avoidVideoTranscoding", "type": "select", "options": []map[string]string{{"value": "inherit", "label": "Inherit (server setting)"}, {"value": "on", "label": "On"}, {"value": "off", "label": "Off"}}, "group": "Playback", "label": "Auto: Avoid Video Transcoding", "description": "Inherit follows Settings → Web Player Video → Avoid Video Transcoding. When mediastorm's first choice would need its video transcoded for the app (codec, HDR or Dolby Vision it does not declare), the Auto version plays the best-ranked release the app can take as it is. Up to 3 more releases are tried; versions picked by hand are played as they are. With video transcoding disabled this matters most: a release the app cannot take does not play at all."},
	{"key": "copyHevc", "type": "boolean", "group": "Playback", "label": "Pass Through HEVC/AV1", "description": "Copy HEVC and AV1 video to Jellyfin apps and browsers that decode it, instead of converting it to H.264."},
	{"key": "copyHdr", "type": "boolean", "group": "Playback", "label": "Pass Through HDR", "description": "Keep HDR10/HDR10+/HLG for clients that declare HDR support; others get a tone-mapped SDR transcode."},
	{"key": "copyDolbyVision", "type": "boolean", "group": "Playback", "label": "Pass Through Dolby Vision", "description": "Keep Dolby Vision for clients that declare it (Safari, some TVs), or play profile 8 as its HDR10/HLG base layer."},
	{"key": "disableVideoTranscoding", "type": "select", "options": []map[string]string{{"value": "inherit", "label": "Inherit (server setting)"}, {"value": "on", "label": "On"}, {"value": "off", "label": "Off"}}, "group": "Playback", "label": "Disable Video Transcoding", "description": "Inherit follows Settings → Web Player Video → Disable Video Transcoding; Off transcodes for Jellyfin apps even when that is on. On: never re-encode video for Jellyfin apps. Video is always copied, even when the app does not report support for the codec or HDR format (it may then play without picture or with wrong colours), and a stream that cannot be copied does not play. Live TV is then passed through as received, audio included."},
	{"key": "disableAudioTranscoding", "type": "select", "options": []map[string]string{{"value": "inherit", "label": "Inherit (server setting)"}, {"value": "on", "label": "On"}, {"value": "off", "label": "Off"}}, "group": "Playback", "label": "Disable Audio Transcoding", "description": "Inherit follows Settings → Web Player Video → Disable Audio Transcoding; Off converts audio for Jellyfin apps even when that is on. On: never convert audio for Jellyfin apps. Tracks the app cannot decode (e.g. TrueHD, DTS or E-AC-3 in Chrome) then play silently."},
}

// defaultJellyfinWebDir is where the bridge looks for jellyfin-web when no
// directory is set (mount a build there in Docker).
const defaultJellyfinWebDir = "/app/jellyfin-web"

// jellyfinWebClient tells the page whether a jellyfin-web build is in place.
type jellyfinWebClient struct {
	Dir   string `json:"dir"`
	Found bool   `json:"found"`
	// Managed: the automatically updated copy is served.
	Managed bool `json:"managed,omitempty"`
	// AutoUpdate is the state of the automatic updates (when available).
	AutoUpdate *jellyfinweb.Status `json:"autoUpdate,omitempty"`
}

type jellyfinBridgeResponse struct {
	Settings  config.JellyfinBridgeSettings `json:"settings"`
	Status    JellyfinBridgeStatus          `json:"status"`
	WebClient jellyfinWebClient             `json:"webClient"`
	Fields    []map[string]any              `json:"fields"`
}

// webClientState mirrors the bridge's choice (jellyfinbridge webClientDir).
func (a *JellyfinBridgeAdmin) webClientState(s config.JellyfinBridgeSettings) jellyfinWebClient {
	var state jellyfinWebClient
	if a.web != nil {
		status := a.web.Status()
		state.AutoUpdate = &status
		if dir := a.web.Dir(); s.WebClientAutoUpdate && dir != "" {
			state.Dir, state.Found, state.Managed = dir, true, true
			return state
		}
	}
	state.Dir = strings.TrimSpace(s.WebClientDir)
	if state.Dir == "" {
		state.Dir = defaultJellyfinWebDir
	}
	st, err := os.Stat(filepath.Join(state.Dir, "index.html"))
	state.Found = err == nil && !st.IsDir()
	return state
}

func (a *JellyfinBridgeAdmin) write(w http.ResponseWriter, status int, s config.JellyfinBridgeSettings) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(jellyfinBridgeResponse{Settings: s, Status: a.ctrl.Status(), WebClient: a.webClientState(s), Fields: jellyfinBridgeFields})
}

func writeBridgeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// Get returns the bridge settings, its status and the form fields.
func (a *JellyfinBridgeAdmin) Get(w http.ResponseWriter, r *http.Request) {
	s, err := a.cfg.Load()
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.write(w, http.StatusOK, s.JellyfinBridge)
}

// Put saves the bridge settings and starts, stops or restarts the bridge.
func (a *JellyfinBridgeAdmin) Put(w http.ResponseWriter, r *http.Request) {
	var in config.JellyfinBridgeSettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeBridgeError(w, http.StatusBadRequest, "invalid settings: "+err.Error())
		return
	}
	if in.Port < 1 || in.Port > 65535 {
		writeBridgeError(w, http.StatusBadRequest, "port must be between 1 and 65535")
		return
	}
	if in.ReleaseVersions < 0 || in.ReleaseVersions > maxJellyfinReleaseVersions {
		writeBridgeError(w, http.StatusBadRequest, "release versions must be between 0 and 50")
		return
	}
	if in.PlaybackInfoWaitSeconds < 0 || in.PlaybackInfoWaitSeconds > 300 {
		writeBridgeError(w, http.StatusBadRequest, "resolve wait must be between 0 and 300 seconds")
		return
	}
	in.Host = strings.TrimSpace(in.Host)
	in.ServerName = strings.TrimSpace(in.ServerName)
	in.WebClientDir = strings.TrimSpace(in.WebClientDir)
	proxies := in.TrustedProxies[:0:0]
	for _, p := range in.TrustedProxies {
		if p = strings.TrimSpace(p); p != "" {
			proxies = append(proxies, p)
		}
	}
	in.TrustedProxies = proxies
	baseURL, ok := config.NormalizeJellyfinBaseURL(in.BaseURL)
	if !ok {
		writeBridgeError(w, http.StatusBadRequest, "base URL must be a path such as /jellyfin (letters, digits, - _ . ~) that does not start with one of the bridge's own paths (/web, /users, /items, ...)")
		return
	}
	in.BaseURL = baseURL

	wasActive := false
	if err := a.cfg.Update(func(s *config.Settings) error {
		in.ServerID = s.JellyfinBridge.ServerID // the clients' identity of this server
		wasActive = s.JellyfinBridge.Enabled && s.JellyfinBridge.WebClientAutoUpdate
		s.JellyfinBridge = in
		return nil
	}); err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// A listener that cannot start (port in use) is reported in the status;
	// the settings stay saved.
	_ = a.ctrl.Apply(in)
	if in.Enabled && in.WebClientAutoUpdate && !wasActive && a.web != nil {
		// Turned on (with the bridge on, as the daily check requires):
		// download now rather than at the next daily check.
		a.web.Start(webClientUpdateTimeout)
	}
	a.write(w, http.StatusOK, in)
}

const webClientUpdateTimeout = 15 * time.Minute

// UpdateWebClient starts looking for a new jellyfin-web release now (the
// page follows the status until it is done).
func (a *JellyfinBridgeAdmin) UpdateWebClient(w http.ResponseWriter, r *http.Request) {
	if a.web == nil {
		writeBridgeError(w, http.StatusNotFound, "automatic web client updates are not available")
		return
	}
	s, err := a.cfg.Load()
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !s.JellyfinBridge.WebClientAutoUpdate {
		writeBridgeError(w, http.StatusConflict, "turn on Download and Update Automatically first")
		return
	}
	a.web.Start(webClientUpdateTimeout)
	a.write(w, http.StatusAccepted, s.JellyfinBridge)
}
