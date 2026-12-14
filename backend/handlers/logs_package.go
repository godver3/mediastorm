package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"novastream/models"
)

func (h *LogsHandler) SubmitStoredLogsPackage(clientID string) (string, error) {
	frontendLogs, summaries, err := h.readAggregatedFrontendLogs(maxLogLines, clientID)
	if err != nil {
		return "", err
	}
	pasteContent := h.buildCombinedStoredLogsPackage(frontendLogs, summaries)
	pasteContent = redactLogUploadContent(pasteContent)
	return h.submitToPaste(pasteContent)
}

func (h *LogsHandler) SubmitDatabaseSnapshotPackage(ctx context.Context, userID string) (string, error) {
	snapshot, err := h.buildDeidentifiedDatabaseSnapshot(ctx, userID)
	if err != nil {
		return "", err
	}

	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal database snapshot: %w", err)
	}

	var content strings.Builder
	content.WriteString("STRMR DE-IDENTIFIED DATABASE SNAPSHOT\n")
	content.WriteString("=====================================\n")
	content.WriteString("This diagnostic package excludes accounts, sessions, API keys, settings, and raw database connection data.\n")
	content.WriteString("Media IDs and titles are preserved so watch-state bugs can be reproduced.\n\n")
	content.Write(data)

	return h.submitToPaste(redactLogUploadContent(content.String()))
}

func (h *LogsHandler) buildDeidentifiedDatabaseSnapshot(ctx context.Context, userID string) (*deidentifiedDatabaseSnapshot, error) {
	if h.dataStore == nil {
		return nil, fmt.Errorf("database snapshot export is unavailable: datastore is not configured")
	}

	userID = strings.TrimSpace(userID)
	var progressByUser map[string][]models.PlaybackProgress
	var historyByUser map[string][]models.WatchHistoryItem
	var err error

	if userID != "" {
		progress, progressErr := h.dataStore.PlaybackProgress().ListByUser(ctx, userID)
		if progressErr != nil {
			return nil, progressErr
		}
		history, historyErr := h.dataStore.WatchHistory().ListByUser(ctx, userID)
		if historyErr != nil {
			return nil, historyErr
		}
		progressByUser = map[string][]models.PlaybackProgress{userID: progress}
		historyByUser = map[string][]models.WatchHistoryItem{userID: history}
	} else {
		progressByUser, err = h.dataStore.PlaybackProgress().ListAll(ctx)
		if err != nil {
			return nil, err
		}
		historyByUser, err = h.dataStore.WatchHistory().ListAll(ctx)
		if err != nil {
			return nil, err
		}
	}

	aliases := buildDeidentifiedUserAliases(progressByUser, historyByUser)
	users := make([]deidentifiedSnapshotUser, 0, len(aliases))
	userIDs := make([]string, 0, len(aliases))
	for id := range aliases {
		userIDs = append(userIDs, id)
	}
	sort.Strings(userIDs)
	for _, id := range userIDs {
		users = append(users, deidentifiedSnapshotUser{Alias: aliases[id]})
	}

	progressRows := make([]deidentifiedPlaybackProgressRecord, 0)
	for _, id := range userIDs {
		for _, item := range progressByUser[id] {
			progressRows = append(progressRows, deidentifiedPlaybackProgressRecord{
				User:             aliases[id],
				PlaybackProgress: deidentifyPlaybackProgress(item),
			})
		}
	}

	historyRows := make([]deidentifiedWatchHistoryRecord, 0)
	for _, id := range userIDs {
		for _, item := range historyByUser[id] {
			historyRows = append(historyRows, deidentifiedWatchHistoryRecord{
				User:             aliases[id],
				WatchHistoryItem: deidentifyWatchHistoryItem(item),
			})
		}
	}

	scope := "all-users"
	if userID != "" {
		scope = "single-user"
	}
	return &deidentifiedDatabaseSnapshot{
		SchemaVersion: 1,
		SubmittedAt:   time.Now().UTC(),
		Scope:         scope,
		Notes: []string{
			"Real user IDs are replaced with stable aliases in this snapshot only.",
			"Accounts, sessions, credentials, API keys, and application settings are not included.",
			"Filesystem-like local media identifiers are replaced with stable redacted hashes.",
		},
		Users:               users,
		PlaybackProgress:    progressRows,
		WatchHistory:        historyRows,
		PlaybackProgressCnt: len(progressRows),
		WatchHistoryCnt:     len(historyRows),
	}, nil
}

func (h *LogsHandler) ReadCombinedLogEntries(linesCount int, source, clientID string) ([]logEntry, error) {
	source = strings.TrimSpace(strings.ToLower(source))
	if source == "" {
		source = "all"
	}
	clientID = strings.TrimSpace(clientID)

	entries := make([]logEntry, 0, linesCount*2)

	if source == "all" || source == "backend" {
		backendEntries, err := h.readBackendLogEntries(linesCount)
		if err != nil {
			return nil, err
		}
		entries = append(entries, backendEntries...)
	}

	if source == "all" || source == "frontend" {
		frontendEntries, err := h.readFrontendLogEntries(linesCount, clientID)
		if err != nil {
			return nil, err
		}
		entries = append(entries, frontendEntries...)
	}

	sort.SliceStable(entries, func(i, j int) bool {
		aHasTime := !entries[i].Timestamp.IsZero()
		bHasTime := !entries[j].Timestamp.IsZero()
		switch {
		case aHasTime && bHasTime:
			return entries[i].Timestamp.Before(entries[j].Timestamp)
		case aHasTime:
			return false
		case bHasTime:
			return true
		default:
			return entries[i].Line < entries[j].Line
		}
	})

	return entries, nil
}

func (h *LogsHandler) readBackendLogs() (string, error) {
	if h.logFile == "" {
		return "", fmt.Errorf("no log file configured")
	}

	logFile, err := os.Open(h.logFile)
	if err != nil {
		return "", fmt.Errorf("could not open log file %s: %w", h.logFile, err)
	}
	defer logFile.Close()

	// Read last N lines using a ring buffer approach
	lines, err := readLastNLines(logFile, maxLogLines)
	if err != nil {
		return "", err
	}

	return strings.Join(lines, "\n"), nil
}

func (h *LogsHandler) buildCombinedLogPackage(frontendLogs string, snapshot *frontendLogSnapshot) string {
	var combined strings.Builder

	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString("                         STRMR LOG SUBMISSION\n")
	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString(fmt.Sprintf("Submitted: %s\n", time.Now().In(logDisplayLocation()).Format(time.RFC3339)))
	combined.WriteString(fmt.Sprintf("Platform: %s/%s\n", runtime.GOOS, runtime.GOARCH))
	if snapshot != nil {
		combined.WriteString(fmt.Sprintf("Frontend Client: %s\n", snapshot.ClientID))
		if snapshot.DeviceType != "" || snapshot.OS != "" {
			combined.WriteString(fmt.Sprintf("Frontend Device: %s %s\n", snapshot.DeviceType, snapshot.OS))
		}
		if snapshot.AppVersion != "" {
			combined.WriteString(fmt.Sprintf("Frontend App Version: %s\n", snapshot.AppVersion))
		}
		combined.WriteString(fmt.Sprintf("Frontend Uploaded: %s\n", snapshot.UploadedAt.In(logDisplayLocation()).Format(time.RFC3339)))
	}
	combined.WriteString("\n")

	if snapshot != nil {
		h.writeNativeDiagnosticsSection(&combined, []string{snapshot.ClientID})
	}

	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString("                           BACKEND LOGS\n")
	combined.WriteString(fmt.Sprintf("                     (last %d lines)\n", maxLogLines))
	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n\n")

	backendLogs, err := h.readBackendLogs()
	if err != nil {
		combined.WriteString(fmt.Sprintf("[Error reading backend logs: %v]\n", err))
	} else if backendLogs == "" {
		combined.WriteString("[No backend logs available]\n")
	} else {
		combined.WriteString(backendLogs)
	}
	combined.WriteString("\n\n")

	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString("                          FRONTEND LOGS\n")
	combined.WriteString(fmt.Sprintf("                     (last %d lines)\n", maxLogLines))
	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n\n")

	frontendLogs = lastNLogLines(frontendLogs, maxLogLines)
	if strings.TrimSpace(frontendLogs) == "" {
		combined.WriteString("[No frontend logs provided]\n")
	} else {
		combined.WriteString(frontendLogs)
	}

	return combined.String()
}

func (h *LogsHandler) buildCombinedStoredLogsPackage(frontendLogs string, summaries []frontendLogSummary) string {
	var combined strings.Builder

	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString("                         STRMR LOG SUBMISSION\n")
	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString(fmt.Sprintf("Submitted: %s\n", time.Now().In(logDisplayLocation()).Format(time.RFC3339)))
	combined.WriteString(fmt.Sprintf("Platform: %s/%s\n", runtime.GOOS, runtime.GOARCH))
	if len(summaries) > 0 {
		combined.WriteString(fmt.Sprintf("Frontend Clients Included: %d\n", len(summaries)))
	}
	combined.WriteString("\n")

	clientIDs := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		clientIDs = append(clientIDs, summary.ClientID)
	}
	h.writeNativeDiagnosticsSection(&combined, clientIDs)

	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString("                           BACKEND LOGS\n")
	combined.WriteString(fmt.Sprintf("                     (last %d lines)\n", maxLogLines))
	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n\n")

	backendLogs, err := h.readBackendLogs()
	if err != nil {
		combined.WriteString(fmt.Sprintf("[Error reading backend logs: %v]\n", err))
	} else if backendLogs == "" {
		combined.WriteString("[No backend logs available]\n")
	} else {
		combined.WriteString(backendLogs)
	}
	combined.WriteString("\n\n")

	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n")
	combined.WriteString("                          FRONTEND LOGS\n")
	combined.WriteString(fmt.Sprintf("                     (last %d lines total)\n", maxLogLines))
	combined.WriteString("═══════════════════════════════════════════════════════════════════════\n\n")

	if len(summaries) == 0 {
		combined.WriteString("[No frontend logs uploaded]\n")
	} else {
		for _, summary := range summaries {
			combined.WriteString(fmt.Sprintf("- %s %s %s uploaded %s\n",
				summary.ClientID,
				strings.TrimSpace(summary.DeviceType),
				strings.TrimSpace(summary.OS),
				summary.UploadedAt.In(logDisplayLocation()).Format(time.RFC3339),
			))
		}
		combined.WriteString("\n")
		if strings.TrimSpace(frontendLogs) == "" {
			combined.WriteString("[No frontend logs available]\n")
		} else {
			combined.WriteString(frontendLogs)
		}
	}

	return combined.String()
}

func (h *LogsHandler) defaultFrontendLogsDir() string {
	if h.logFile != "" {
		return filepath.Join(filepath.Dir(h.logFile), "frontend_logs")
	}
	return filepath.Join(os.TempDir(), "strmr_frontend_logs")
}

func (h *LogsHandler) frontendLogSnapshotPath(clientID string) string {
	return filepath.Join(h.frontendLogsDir, urlSafeFileName(clientID)+".json")
}

func (h *LogsHandler) saveFrontendLogSnapshot(snapshot frontendLogSnapshot) error {
	h.frontendLogsMu.Lock()
	defer h.frontendLogsMu.Unlock()

	if err := os.MkdirAll(h.frontendLogsDir, 0o755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(h.frontendLogSnapshotPath(snapshot.ClientID), data, 0o644)
}

func (h *LogsHandler) readFrontendLogSnapshotByPath(path string) (*frontendLogSnapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var snapshot frontendLogSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, err
	}

	return &snapshot, nil
}

func countLogLines(logs string) int {
	trimmed := strings.TrimSpace(logs)
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "\n") + 1
}

func urlSafeFileName(value string) string {
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "..", "_")
	return replacer.Replace(strings.TrimSpace(value))
}

func buildDeidentifiedUserAliases(
	progressByUser map[string][]models.PlaybackProgress,
	historyByUser map[string][]models.WatchHistoryItem,
) map[string]string {
	ids := make([]string, 0, len(progressByUser)+len(historyByUser))
	seen := make(map[string]struct{}, len(progressByUser)+len(historyByUser))
	for id := range progressByUser {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	for id := range historyByUser {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)

	aliases := make(map[string]string, len(ids))
	for i, id := range ids {
		aliases[id] = fmt.Sprintf("user_%d", i+1)
	}
	return aliases
}

func deidentifyPlaybackProgress(item models.PlaybackProgress) models.PlaybackProgress {
	item.ItemID = deidentifyMediaIdentifier(item.ItemID)
	item.ID = deidentifyMediaKey(item.MediaType, item.ItemID)
	item.SeriesID = deidentifyMediaIdentifier(item.SeriesID)
	item.ExternalIDs = deidentifyExternalIDs(item.ExternalIDs)
	item.AllowedToContinue = nil
	return item
}

func deidentifyWatchHistoryItem(item models.WatchHistoryItem) models.WatchHistoryItem {
	item.ItemID = deidentifyMediaIdentifier(item.ItemID)
	item.ID = deidentifyMediaKey(item.MediaType, item.ItemID)
	item.SeriesID = deidentifyMediaIdentifier(item.SeriesID)
	item.ExternalIDs = deidentifyExternalIDs(item.ExternalIDs)
	return item
}

func deidentifyMediaKey(mediaType, itemID string) string {
	mediaType = strings.TrimSpace(mediaType)
	itemID = strings.TrimSpace(itemID)
	if mediaType == "" {
		return itemID
	}
	if itemID == "" {
		return mediaType
	}
	return mediaType + ":" + itemID
}

func deidentifyExternalIDs(ids map[string]string) map[string]string {
	if len(ids) == 0 {
		return nil
	}
	result := make(map[string]string, len(ids))
	for key, value := range ids {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		result[key] = deidentifyMediaIdentifier(value)
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func deidentifyMediaIdentifier(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if looksLikeFilesystemIdentifier(value) {
		return "redacted-local:" + stableDiagnosticHash(value)
	}
	return value
}

func looksLikeFilesystemIdentifier(value string) bool {
	lower := strings.ToLower(value)
	return strings.HasPrefix(lower, "file:") ||
		strings.HasPrefix(lower, "localmedia:") ||
		strings.HasPrefix(lower, "/") ||
		strings.HasPrefix(lower, "\\") ||
		strings.Contains(lower, "://") ||
		strings.Contains(lower, ":\\") ||
		strings.Contains(lower, "/volumes/") ||
		strings.Contains(lower, "/users/") ||
		strings.Contains(lower, "/home/")
}
