package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/internal/auth"
	"novastream/internal/datastore"
	"novastream/models"
)

const (
	maxLogLines   = 10_000
	maxUploadSize = 10 << 20 // 10 MB limit for frontend logs
	logRedacted   = "<redacted>"
)

var logRedactionPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{
		pattern:     regexp.MustCompile(`(?i)("x-account-password"\s*:\s*)(?:"(?:[^"\\]|\\.)*"|\[\s*(?:"(?:[^"\\]|\\.)*"\s*(?:,\s*"(?:[^"\\]|\\.)*"\s*)*)?\])`),
		replacement: `${1}"` + logRedacted + `"`,
	},
	{
		pattern:     regexp.MustCompile(`(?im)(^[^\r\n]*?\bx-account-password\s*[:=]\s*)[^\r\n]*`),
		replacement: `${1}` + logRedacted,
	},
	{
		pattern:     regexp.MustCompile(`(?i)(authorization\s*[:=]\s*bearer\s+)[^\s"',;]+`),
		replacement: `${1}` + logRedacted,
	},
	{
		pattern:     regexp.MustCompile(`(?i)(\b(?:x-pin|x-api-key|api-key|x-plex-token|plex-token)\s*[:=]\s*)[^\s"',;]+`),
		replacement: `${1}` + logRedacted,
	},
	{
		pattern:     regexp.MustCompile(`(?i)([?&](?:token|api[_-]?key|apikey|access[_-]?token|refresh[_-]?token|client[_-]?secret|password|pass|pin)=)[^&\s"'<>]+`),
		replacement: `${1}` + logRedacted,
	},
	{
		pattern:     regexp.MustCompile(`(?i)(["']?(?:api[_-]?key|apikey|x-account-password|homepageApiKey|tmdbApiKey|tvdbApiKey|aiApiKey|geminiApiKey|youtubeProxyUrl|fallbackApiKey|openSubtitlesPassword|subdlApiKey|subsourceApiKey|token|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|password|passwd|pass|secret|databaseURL|databaseUrl|DATABASE_URL|xtreamUsername|homeWifiSSID|currentSSID|ssid)["']?\s*[:=]\s*["'])([^"']+)(["'])`),
		replacement: `${1}` + logRedacted + `${3}`,
	},
	{
		pattern:     regexp.MustCompile(`(?i)(["']?(?:api[_-]?key|apikey|x-account-password|homepageApiKey|tmdbApiKey|tvdbApiKey|aiApiKey|geminiApiKey|youtubeProxyUrl|fallbackApiKey|openSubtitlesPassword|subdlApiKey|subsourceApiKey|token|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|password|passwd|pass|secret|databaseURL|databaseUrl|DATABASE_URL|xtreamUsername)["']?\s*[:=]\s*)[^\s"',;}]+`),
		replacement: `${1}` + logRedacted,
	},
	{
		// Wi-Fi names contain spaces, and the home setting may list several separated by
		// commas: an unquoted one is redacted to the end of the line.
		pattern:     regexp.MustCompile(`(?i)(["']?(?:homeWifiSSID|currentSSID|ssid)["']?\s*[:=]\s*)[^\s"'}][^\r\n"'}]*`),
		replacement: `${1}` + logRedacted,
	},
	{
		pattern:     regexp.MustCompile(`([a-z][a-z0-9+.-]*://[^/\s:@]+:)[^@/\s]+@`),
		replacement: `${1}` + logRedacted + `@`,
	},
	{
		pattern:     regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>]+`),
		replacement: "<redacted-url>",
	},
	{
		pattern:     regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`),
		replacement: logRedacted,
	},
	{
		pattern:     regexp.MustCompile(`(?i)("path"\s*:\s*"[^"]*homeWifiSSID"[^}\r\n]*"before"\s*:\s*")[^"]*`),
		replacement: `${1}` + logRedacted,
	},
	{
		pattern:     regexp.MustCompile(`(?i)("path"\s*:\s*"[^"]*homeWifiSSID"[^}\r\n]*"after"\s*:\s*")[^"]*`),
		replacement: `${1}` + logRedacted,
	},
}

// pasteService defines a paste service configuration
type pasteService struct {
	name         string
	url          string
	urlPrefix    string            // if response is a key, prepend this to form the full URL
	headers      map[string]string // additional headers to send
	jsonKeyField string            // if non-empty, parse JSON response and extract this field as the key
}

// pasteServices is the ordered list of paste services to try
var pasteServices = []pasteService{
	{
		name: "paste.c-net.org",
		url:  "https://paste.c-net.org/",
		headers: map[string]string{
			"Content-Type": "text/plain; charset=utf-8",
			"x-uuid":       "1",
		},
	},
	{
		name: "paste.rs",
		url:  "https://paste.rs",
		headers: map[string]string{
			"Content-Type": "text/plain; charset=utf-8",
		},
	},
	{
		name:         "bytebin.lucko.me",
		url:          "https://bytebin.lucko.me/post",
		urlPrefix:    "https://bytebin.lucko.me/",
		jsonKeyField: "key",
		headers: map[string]string{
			"Content-Type": "text/plain; charset=utf-8",
		},
	},
	{
		name:         "pastes.dev",
		url:          "https://api.pastes.dev/post",
		urlPrefix:    "https://pastes.dev/",
		jsonKeyField: "key",
		headers: map[string]string{
			"Content-Type": "text/plain; charset=utf-8",
		},
	},
}

type LogsHandler struct {
	logger          *log.Logger
	logFile         string // path to the backend log file
	frontendLogsDir string
	frontendLogsMu  sync.RWMutex
	dataStore       *datastore.DataStore
	clients         logClientActivityService
}

type logClientActivityService interface {
	UpdateLastSeen(id string) error
}

type submitLogsRequest struct {
	FrontendLogs string `json:"frontendLogs"`
}

type uploadFrontendLogsRequest struct {
	FrontendLogs string `json:"frontendLogs"`
	DeviceType   string `json:"deviceType,omitempty"`
	OS           string `json:"os,omitempty"`
	AppVersion   string `json:"appVersion,omitempty"`
}

type submitDatabaseSnapshotRequest struct {
	UserID string `json:"userId,omitempty"`
}

type frontendLogSnapshot struct {
	ClientID     string    `json:"clientId"`
	DeviceType   string    `json:"deviceType,omitempty"`
	OS           string    `json:"os,omitempty"`
	AppVersion   string    `json:"appVersion,omitempty"`
	UploadedAt   time.Time `json:"uploadedAt"`
	LogCount     int       `json:"logCount"`
	FrontendLogs string    `json:"frontendLogs"`
}

type frontendLogSummary struct {
	ClientID    string     `json:"clientId"`
	Name        string     `json:"name,omitempty"`
	DeviceName  string     `json:"deviceName,omitempty"`
	DeviceType  string     `json:"deviceType,omitempty"`
	OS          string     `json:"os,omitempty"`
	AppVersion  string     `json:"appVersion,omitempty"`
	ProfileName string     `json:"profileName,omitempty"`
	LastSeenAt  *time.Time `json:"lastSeenAt,omitempty"`
	UploadedAt  time.Time  `json:"uploadedAt"`
	LogCount    int        `json:"logCount"`
}

type logEntry struct {
	Origin    string    `json:"origin"`
	ClientID  string    `json:"clientId,omitempty"`
	Timestamp time.Time `json:"timestamp,omitempty"`
	Line      string    `json:"line"`
}

type submitLogsResponse struct {
	URL   string `json:"url,omitempty"`
	Error string `json:"error,omitempty"`
}

type deidentifiedDatabaseSnapshot struct {
	SchemaVersion       int                                  `json:"schemaVersion"`
	SubmittedAt         time.Time                            `json:"submittedAt"`
	Scope               string                               `json:"scope"`
	Notes               []string                             `json:"notes"`
	Users               []deidentifiedSnapshotUser           `json:"users"`
	PlaybackProgress    []deidentifiedPlaybackProgressRecord `json:"playbackProgress"`
	WatchHistory        []deidentifiedWatchHistoryRecord     `json:"watchHistory"`
	PlaybackProgressCnt int                                  `json:"playbackProgressCount"`
	WatchHistoryCnt     int                                  `json:"watchHistoryCount"`
}

type deidentifiedSnapshotUser struct {
	Alias string `json:"alias"`
}

type deidentifiedPlaybackProgressRecord struct {
	User string `json:"user"`
	models.PlaybackProgress
}

type deidentifiedWatchHistoryRecord struct {
	User string `json:"user"`
	models.WatchHistoryItem
}

func NewLogsHandler(logger *log.Logger, logFile string) *LogsHandler {
	h := &LogsHandler{
		logger:  logger,
		logFile: logFile,
	}
	if h.logger == nil {
		h.logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	h.frontendLogsDir = h.defaultFrontendLogsDir()
	return h
}

func (h *LogsHandler) SetDataStore(store *datastore.DataStore) {
	h.dataStore = store
}

func (h *LogsHandler) SetClientsService(service logClientActivityService) {
	h.clients = service
}

func (h *LogsHandler) Submit(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		h.respondError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var payload submitLogsRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxUploadSize))
	if err := decoder.Decode(&payload); err != nil {
		h.respondError(w, fmt.Sprintf("invalid payload: %v", err), http.StatusBadRequest)
		return
	}

	// The combined package embeds the server log, which can contain other
	// users' activity. Non-admin accounts may only send the client logs they
	// supplied themselves.
	submit := h.SubmitLogsPackage
	if !auth.IsMaster(r) {
		submit = h.submitClientLogsPackage
	}
	pasteURL, err := submit(payload.FrontendLogs, nil)
	if err != nil {
		h.logger.Printf("[logs] Failed to submit to paste service: %v", err)
		h.respondError(w, fmt.Sprintf("failed to submit logs: %v", err), http.StatusInternalServerError)
		return
	}

	h.logger.Printf("[logs] Successfully submitted logs to %s", pasteURL)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(submitLogsResponse{URL: pasteURL})
}

func (h *LogsHandler) UploadFrontendLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		h.respondError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	clientID := strings.TrimSpace(r.Header.Get("X-Client-ID"))
	if clientID == "" {
		h.respondError(w, "client id is required", http.StatusBadRequest)
		return
	}

	var payload uploadFrontendLogsRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxUploadSize))
	if err := decoder.Decode(&payload); err != nil {
		h.respondError(w, fmt.Sprintf("invalid payload: %v", err), http.StatusBadRequest)
		return
	}

	snapshot := frontendLogSnapshot{
		ClientID:     clientID,
		DeviceType:   strings.TrimSpace(payload.DeviceType),
		OS:           strings.TrimSpace(payload.OS),
		AppVersion:   strings.TrimSpace(payload.AppVersion),
		UploadedAt:   time.Now().UTC(),
		LogCount:     countLogLines(payload.FrontendLogs),
		FrontendLogs: redactLogUploadContent(payload.FrontendLogs),
	}

	if err := h.saveFrontendLogSnapshot(snapshot); err != nil {
		h.logger.Printf("[logs] Failed to store frontend logs for client %s: %v", clientID, err)
		h.respondError(w, fmt.Sprintf("failed to store frontend logs: %v", err), http.StatusInternalServerError)
		return
	}
	// The app deletes its pending native crash batch once an upload succeeds, so
	// fail the upload rather than acknowledge a batch that was not retained.
	if stored, err := h.retainNativeDiagnostics(snapshot); err != nil {
		h.logger.Printf("[logs] Failed to retain native diagnostics for client %s: %v", clientID, err)
		h.respondError(w, fmt.Sprintf("failed to store native diagnostics: %v", err), http.StatusInternalServerError)
		return
	} else if stored {
		h.logger.Printf("[logs] Retained native crash diagnostics for client %s", truncateLogIdentifier(clientID))
	}
	if h.clients != nil {
		if err := h.clients.UpdateLastSeen(clientID); err != nil {
			h.logger.Printf("[logs] Failed to update last seen for client %s: %v", clientID, err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"clientId":   snapshot.ClientID,
		"logCount":   snapshot.LogCount,
		"uploadedAt": snapshot.UploadedAt,
	})
}

func (h *LogsHandler) SubmitDatabaseSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		h.respondError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// The snapshot covers every profile's watch data, so it is admin-only.
	if !auth.IsMaster(r) {
		h.respondError(w, "admin access required", http.StatusForbidden)
		return
	}

	var payload submitDatabaseSnapshotRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := decoder.Decode(&payload); err != nil && err != io.EOF {
		h.respondError(w, fmt.Sprintf("invalid payload: %v", err), http.StatusBadRequest)
		return
	}

	pasteURL, err := h.SubmitDatabaseSnapshotPackage(r.Context(), payload.UserID)
	if err != nil {
		h.logger.Printf("[logs] Failed to submit deidentified database snapshot: %v", err)
		h.respondError(w, fmt.Sprintf("failed to submit database snapshot: %v", err), http.StatusInternalServerError)
		return
	}

	h.logger.Printf("[logs] Successfully submitted deidentified database snapshot to %s", pasteURL)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(submitLogsResponse{URL: pasteURL})
}

func (h *LogsHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *LogsHandler) ListFrontendLogSummaries() ([]frontendLogSummary, error) {
	h.frontendLogsMu.RLock()
	defer h.frontendLogsMu.RUnlock()

	entries, err := os.ReadDir(h.frontendLogsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	summaries := make([]frontendLogSummary, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		snapshot, err := h.readFrontendLogSnapshotByPath(filepath.Join(h.frontendLogsDir, entry.Name()))
		if err != nil {
			continue
		}

		summaries = append(summaries, frontendLogSummary{
			ClientID:   snapshot.ClientID,
			DeviceType: snapshot.DeviceType,
			OS:         snapshot.OS,
			AppVersion: snapshot.AppVersion,
			UploadedAt: snapshot.UploadedAt,
			LogCount:   snapshot.LogCount,
		})
	}

	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].UploadedAt.After(summaries[j].UploadedAt)
	})

	return summaries, nil
}

func (h *LogsHandler) GetFrontendLogSnapshot(clientID string) (*frontendLogSnapshot, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, fmt.Errorf("client id is required")
	}

	h.frontendLogsMu.RLock()
	defer h.frontendLogsMu.RUnlock()

	path := h.frontendLogSnapshotPath(clientID)
	snapshot, err := h.readFrontendLogSnapshotByPath(path)
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

func (h *LogsHandler) SubmitLogsPackage(frontendLogs string, snapshot *frontendLogSnapshot) (string, error) {
	pasteContent := h.buildCombinedLogPackage(frontendLogs, snapshot)
	pasteContent = redactLogUploadContent(pasteContent)
	return h.submitToPaste(pasteContent)
}

// submitClientLogsPackage uploads only the caller-supplied client logs, without
// the server log.
func (h *LogsHandler) submitClientLogsPackage(frontendLogs string, _ *frontendLogSnapshot) (string, error) {
	var b strings.Builder
	b.WriteString("STRMR CLIENT LOG SUBMISSION\n")
	b.WriteString(fmt.Sprintf("Submitted: %s\n\n", time.Now().In(logDisplayLocation()).Format(time.RFC3339)))
	frontendLogs = lastNLogLines(frontendLogs, maxLogLines)
	if strings.TrimSpace(frontendLogs) == "" {
		b.WriteString("[No frontend logs provided]\n")
	} else {
		b.WriteString(frontendLogs)
	}
	return h.submitToPaste(redactLogUploadContent(b.String()))
}

var likelySecretTokenPattern = regexp.MustCompile(`\b[A-Za-z0-9_-]{32,}\b`)
