package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/internal/auth"
	"novastream/internal/profileaccess"
	"novastream/models"
	"novastream/services/recordings"

	"github.com/gorilla/mux"
)

func (w *recordingRangeDiagnosticWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytesWritten += int64(n)
	return n, err
}

func (w *recordingRangeDiagnosticWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (h *RecordingsHandler) requestWithRecordingStreamMetadata(r *http.Request, recording *models.Recording) *http.Request {
	if r == nil || recording == nil {
		return r
	}
	cloned := r.Clone(r.Context())
	u := *r.URL
	q := u.Query()
	if strings.TrimSpace(q.Get("profileId")) == "" && strings.TrimSpace(recording.UserID) != "" {
		q.Set("profileId", recording.UserID)
	}
	if strings.TrimSpace(q.Get("profileName")) == "" {
		if profileName := h.profileNameForProfile(recording.UserID); profileName != "" {
			q.Set("profileName", profileName)
		}
	}
	if strings.TrimSpace(q.Get("mediaType")) == "" {
		q.Set("mediaType", "channel")
	}
	if strings.TrimSpace(q.Get("itemId")) == "" {
		if tvgID := strings.TrimSpace(recording.TvgID); tvgID != "" {
			q.Set("itemId", tvgID)
		} else if channelID := strings.TrimSpace(recording.ChannelID); channelID != "" {
			q.Set("itemId", channelID)
		}
	}
	if title := normalizeRecordingDisplayText(q.Get("title")); title != "" {
		q.Set("title", title)
	} else {
		if title := normalizeRecordingDisplayText(recording.Title); title != "" {
			q.Set("title", title)
		} else if channelName := normalizeRecordingDisplayText(recording.ChannelName); channelName != "" {
			q.Set("title", channelName)
		}
	}
	u.RawQuery = q.Encode()
	cloned.URL = &u
	return cloned
}

func normalizeRecordingDisplayText(value string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(value), "+", " ")
	return strings.Join(strings.Fields(normalized), " ")
}

func (h *RecordingsHandler) streamGrowingRecording(w http.ResponseWriter, r *http.Request, recordingID, outputPath string) error {
	file, err := os.Open(outputPath)
	if err != nil {
		return err
	}
	defer file.Close()

	// Native players seek with byte ranges. Serve a snapshot of the bytes already
	// recorded so a seek does not restart playback at the beginning of the file.
	if r.Header.Get("Range") != "" {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "video/mp2t")
		http.ServeContent(w, r, filepath.Base(outputPath), info.ModTime(), file)
		return nil
	}

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Accept-Ranges", "none")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	buf := make([]byte, 256*1024)
	var offset int64
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		n, readErr := file.Read(buf)
		if n > 0 {
			offset += int64(n)
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
		}

		if readErr == nil {
			continue
		}
		if !errors.Is(readErr, io.EOF) {
			return readErr
		}

		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case <-ticker.C:
		}

		info, statErr := file.Stat()
		if statErr == nil && info.Size() > offset {
			continue
		}

		latest, getErr := h.service.Get(recordingID)
		if getErr == nil && latest != nil && latest.Status != models.RecordingStatusRunning {
			if statErr == nil && info.Size() <= offset {
				return nil
			}
		}
	}
}

func (h *RecordingsHandler) accountIDForProfile(profileID string) string {
	if h.users == nil || profileID == "" {
		return ""
	}
	for _, user := range h.users.ListAll() {
		if user.ID == profileID {
			return user.AccountID
		}
	}
	return ""
}

func (h *RecordingsHandler) profileNameForProfile(profileID string) string {
	if h.users == nil || profileID == "" {
		return ""
	}
	for _, user := range h.users.ListAll() {
		if user.ID == profileID {
			return user.Name
		}
	}
	return ""
}

func (h *RecordingsHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *RecordingsHandler) ListRules(w http.ResponseWriter, r *http.Request) {
	if h.rules == nil {
		http.Error(w, "recording rules unavailable", http.StatusServiceUnavailable)
		return
	}
	profileID, ok := h.requestProfile(w, r, r.URL.Query().Get("profileId"))
	if !ok {
		return
	}
	rules, err := h.rules.ListRules(profileID, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if rules == nil {
		rules = []models.RecordingRule{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"rules": rulesWithEffectiveKeep(rules, h.defaultKeep())})
}

func (h *RecordingsHandler) CreateRule(w http.ResponseWriter, r *http.Request) {
	if h.rules == nil {
		http.Error(w, "recording rules unavailable", http.StatusServiceUnavailable)
		return
	}
	var payload models.CreateRecordingRuleRequest
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	profileID, ok := h.requestProfile(w, r, payload.ProfileID)
	if !ok {
		return
	}
	before, after := h.defaultRecordingPadding(profileID)
	if payload.PaddingBeforeSeconds != nil {
		before = *payload.PaddingBeforeSeconds
	}
	if payload.PaddingAfterSeconds != nil {
		after = *payload.PaddingAfterSeconds
	}
	// A rule given no keep follows the server's default keep.
	keep := models.RecordingKeep{Mode: models.RecordingKeepDefault}
	if payload.Keep != nil {
		var err error
		if keep, err = recordings.NormalizeKeep(*payload.Keep); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	rule, err := h.rules.CreateRule(models.RecordingRule{
		UserID: profileID, MatchType: payload.MatchType, Pattern: payload.Pattern,
		ChannelID: payload.ChannelID, TvgID: payload.TvgID, ChannelName: payload.ChannelName,
		AllChannels: payload.AllChannels, NewOnly: payload.NewOnly, PaddingBeforeSeconds: before, PaddingAfterSeconds: after,
		Keep: keep,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(h.ruleResponse(rule))
}

func (h *RecordingsHandler) UpdateRule(w http.ResponseWriter, r *http.Request) {
	if h.rules == nil {
		http.Error(w, "recording rules unavailable", http.StatusServiceUnavailable)
		return
	}
	rule, ok := h.authorizedRule(w, r)
	if !ok {
		return
	}
	var update models.UpdateRecordingRuleRequest
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(update.ProfileID) != "" && update.ProfileID != rule.UserID {
		http.Error(w, "recording rule profile does not match", http.StatusBadRequest)
		return
	}
	if update.Keep != nil {
		keep, err := recordings.NormalizeKeep(*update.Keep)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		update.Keep = &keep
	}
	updated, err := h.rules.UpdateRule(rule.ID, update)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.ruleResponse(updated))
}

func (h *RecordingsHandler) DeleteRule(w http.ResponseWriter, r *http.Request) {
	if h.rules == nil {
		http.Error(w, "recording rules unavailable", http.StatusServiceUnavailable)
		return
	}
	rule, ok := h.authorizedRule(w, r)
	if !ok {
		return
	}
	if err := h.rules.DeleteRule(rule.ID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *RecordingsHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	profileID, ok := h.requestProfile(w, r, r.URL.Query().Get("profileId"))
	if !ok {
		return
	}
	before, after := h.defaultRecordingPadding(profileID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(models.RecordingSettings{
		PaddingBeforeSeconds: models.IntPtr(before), PaddingAfterSeconds: models.IntPtr(after),
	})
}

func (h *RecordingsHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	if h.userSettings == nil {
		http.Error(w, "recording settings unavailable", http.StatusServiceUnavailable)
		return
	}
	var update models.UpdateRecordingSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	profileID, ok := h.requestProfile(w, r, update.ProfileID)
	if !ok {
		return
	}
	if update.PaddingBeforeSeconds < 0 || update.PaddingBeforeSeconds > 3600 || update.PaddingAfterSeconds < 0 || update.PaddingAfterSeconds > 3600 {
		http.Error(w, "recording buffers must be between 0 and 60 minutes", http.StatusBadRequest)
		return
	}
	recordings := models.RecordingSettings{
		PaddingBeforeSeconds: models.IntPtr(update.PaddingBeforeSeconds),
		PaddingAfterSeconds:  models.IntPtr(update.PaddingAfterSeconds),
	}
	if err := h.userSettings.UpdateRecordings(profileID, recordings); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(recordings)
}

func (h *RecordingsHandler) authorizedRule(w http.ResponseWriter, r *http.Request) (*models.RecordingRule, bool) {
	rule, err := h.rules.GetRule(strings.TrimSpace(mux.Vars(r)["ruleID"]))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	if rule == nil {
		http.Error(w, "recording rule not found", http.StatusNotFound)
		return nil, false
	}
	if auth.IsMaster(r) && !h.requireExistingProfile(w, rule.UserID) || !h.requireStoredProfile(w, r, rule.UserID) {
		return nil, false
	}
	return rule, true
}

// requireStoredProfile checks access to the profile a recording or rule belongs
// to. That one may be locked by a PIN although the request names another
// profile, or none.
func (h *RecordingsHandler) requireStoredProfile(w http.ResponseWriter, r *http.Request, profileID string) bool {
	if auth.IsMaster(r) {
		return true
	}
	if _, ok := h.requireProfileOwnership(w, r, profileID); !ok {
		return false
	}
	if session, ok := auth.GetSession(r); ok && session.Scope == models.SessionScopeStream {
		return true // bound to its source where the request came in
	}
	return profileaccess.CheckResource(w, r, profileID, "")
}

func (h *RecordingsHandler) requestProfile(w http.ResponseWriter, r *http.Request, rawProfileID string) (string, bool) {
	if !auth.IsMaster(r) {
		return h.requireProfileOwnership(w, r, rawProfileID)
	}
	if !h.requireExistingProfile(w, rawProfileID) {
		return "", false
	}
	return strings.TrimSpace(rawProfileID), true
}

func (h *RecordingsHandler) requireExistingProfile(w http.ResponseWriter, rawProfileID string) bool {
	profileID := strings.TrimSpace(rawProfileID)
	if profileID == "" {
		http.Error(w, "profileId is required", http.StatusBadRequest)
		return false
	}
	if h.users == nil || !h.users.Exists(profileID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return false
	}
	return true
}

func (h *RecordingsHandler) defaultRecordingPadding(profileID string) (int, int) {
	defaults := models.DefaultUserSettings().Recordings
	before := models.IntVal(defaults.PaddingBeforeSeconds, 300)
	after := models.IntVal(defaults.PaddingAfterSeconds, 300)
	if h.userSettings == nil {
		return before, after
	}
	settings, err := h.userSettings.Get(profileID)
	if err != nil || settings == nil {
		return before, after
	}
	return models.IntVal(settings.Recordings.PaddingBeforeSeconds, before), models.IntVal(settings.Recordings.PaddingAfterSeconds, after)
}

func (h *RecordingsHandler) requireProfileOwnership(w http.ResponseWriter, r *http.Request, rawProfileID string) (string, bool) {
	profileID := strings.TrimSpace(rawProfileID)
	if profileID == "" {
		http.Error(w, "profileId is required", http.StatusBadRequest)
		return "", false
	}
	if h.users != nil && !h.users.Exists(profileID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return "", false
	}
	accountID := auth.GetAccountID(r)
	if accountID == "" || h.users == nil || !h.users.BelongsToAccount(profileID, accountID) {
		http.Error(w, "profile not found", http.StatusNotFound)
		return "", false
	}
	return profileID, true
}

func parseStatuses(values []string) []models.RecordingStatus {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[models.RecordingStatus]bool)
	var statuses []models.RecordingStatus
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			status := models.RecordingStatus(strings.TrimSpace(part))
			if status == "" || seen[status] {
				continue
			}
			seen[status] = true
			statuses = append(statuses, status)
		}
	}
	return statuses
}
