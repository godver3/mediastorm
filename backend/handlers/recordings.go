package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/recordings"

	"github.com/gorilla/mux"
)

type recordingUsersProvider interface {
	BelongsToAccount(profileID, accountID string) bool
	Exists(id string) bool
	ListAll() []models.User
}

type recordingService interface {
	List(filter models.RecordingListFilter) ([]models.Recording, error)
	Get(id string) (*models.Recording, error)
	CreateFromEPG(req models.CreateEPGRecordingRequest) (models.Recording, error)
	CreateTimeBlock(req models.CreateTimeBlockRecordingRequest) (models.Recording, error)
	Cancel(id string) error
	UpdatePadding(id string, before, after *int) (models.Recording, error)
	Delete(id string) error
	// RecordedContent is how much content a running recording holds when the service follows it
	// (one catching up from its source's DVR window); followed is false otherwise.
	RecordedContent(id string) (content time.Duration, followed bool)
}

type recordingRuleService interface {
	GetRule(id string) (*models.RecordingRule, error)
	ListRules(userID string, includeAll bool) ([]models.RecordingRule, error)
	CreateRule(rule models.RecordingRule) (models.RecordingRule, error)
	UpdateRule(id string, update models.UpdateRecordingRuleRequest) (models.RecordingRule, error)
	DeleteRule(id string) error
}

type recordingUserSettingsService interface {
	Get(userID string) (*models.UserSettings, error)
	UpdateRecordings(userID string, recordings models.RecordingSettings) error
}

type RecordingsHandler struct {
	service      recordingService
	rules        recordingRuleService
	users        recordingUsersProvider
	userSettings recordingUserSettingsService
	cfgManager   *config.Manager
	liveChannels LiveChannelProvider

	// commercials returns comskip's breaks for a recording file (see
	// SetCommercials).
	commercials func(outputPath string) []models.CommercialBreak

	// images serves a recording's picture (see SetImages).
	images func(w http.ResponseWriter, r *http.Request, rec models.Recording, width int)
}

func NewRecordingsHandler(service recordingService, users recordingUsersProvider) *RecordingsHandler {
	return &RecordingsHandler{service: service, users: users}
}

func (h *RecordingsHandler) SetRuleService(service recordingRuleService) { h.rules = service }

// SetLiveAccessProvider binds new recording jobs to account-visible channels.
func (h *RecordingsHandler) SetLiveAccessProvider(manager *config.Manager, channels LiveChannelProvider) {
	h.cfgManager = manager
	h.liveChannels = channels
}

func (h *RecordingsHandler) SetUserSettingsService(service recordingUserSettingsService) {
	h.userSettings = service
}

type createRecordingPayload struct {
	ProfileID            string `json:"profileId"`
	ChannelID            string `json:"channelId"`
	TvgID                string `json:"tvgId"`
	ChannelName          string `json:"channelName"`
	Title                string `json:"title"`
	Description          string `json:"description"`
	SourceURL            string `json:"sourceUrl"`
	Start                string `json:"start"`
	Stop                 string `json:"stop"`
	PaddingBeforeSeconds *int   `json:"paddingBeforeSeconds,omitempty"`
	PaddingAfterSeconds  *int   `json:"paddingAfterSeconds,omitempty"`
}

func (h *RecordingsHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	filter := models.RecordingListFilter{
		Statuses:   parseStatuses(r.URL.Query()["status"]),
		IncludeAll: auth.IsMaster(r),
	}
	if !auth.IsMaster(r) {
		profileID, ok := h.requireProfileOwnership(w, r, r.URL.Query().Get("profileId"))
		if !ok {
			return
		}
		filter.UserID = profileID
	} else if userID := strings.TrimSpace(r.URL.Query().Get("userId")); userID != "" {
		filter.UserID = userID
		filter.IncludeAll = false
	} else if profileID := strings.TrimSpace(r.URL.Query().Get("profileId")); profileID != "" {
		if !h.requireExistingProfile(w, profileID) {
			return
		}
		filter.UserID = profileID
		filter.IncludeAll = false
	}
	recordingsList, err := h.service.List(filter)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if recordingsList == nil {
		recordingsList = []models.Recording{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"recordings": recordingsList})
}

func (h *RecordingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	recordingID := strings.TrimSpace(mux.Vars(r)["recordingID"])
	recording, err := h.service.Get(recordingID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, recordings.ErrRecordingNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if !auth.IsMaster(r) {
		if _, ok := h.requireProfileOwnership(w, r, recording.UserID); !ok {
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(recording)
}

func (h *RecordingsHandler) CreateEPG(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	var payload createRecordingPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	profileID := payload.ProfileID
	if !auth.IsMaster(r) {
		var ok bool
		profileID, ok = h.requireProfileOwnership(w, r, profileID)
		if !ok {
			return
		}
	} else if !h.requireExistingProfile(w, profileID) {
		return
	}
	if !h.bindRecordingChannel(w, r, profileID, &payload) {
		return
	}
	before, after := h.defaultRecordingPadding(profileID)
	if payload.PaddingBeforeSeconds != nil {
		before = *payload.PaddingBeforeSeconds
	}
	if payload.PaddingAfterSeconds != nil {
		after = *payload.PaddingAfterSeconds
	}
	req := models.CreateEPGRecordingRequest{
		ProfileID: profileID, ChannelID: payload.ChannelID, TvgID: payload.TvgID,
		ChannelName: payload.ChannelName, Title: payload.Title, Description: payload.Description,
		SourceURL: payload.SourceURL, Start: payload.Start, Stop: payload.Stop,
		PaddingBeforeSeconds: before, PaddingAfterSeconds: after,
	}
	recording, err := h.service.CreateFromEPG(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(recording)
}

func (h *RecordingsHandler) CreateTimeBlock(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	var payload createRecordingPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	profileID := payload.ProfileID
	if !auth.IsMaster(r) {
		var ok bool
		profileID, ok = h.requireProfileOwnership(w, r, profileID)
		if !ok {
			return
		}
	} else if !h.requireExistingProfile(w, profileID) {
		return
	}
	if !h.bindRecordingChannel(w, r, profileID, &payload) {
		return
	}
	before, after := h.defaultRecordingPadding(profileID)
	if payload.PaddingBeforeSeconds != nil {
		before = *payload.PaddingBeforeSeconds
	}
	if payload.PaddingAfterSeconds != nil {
		after = *payload.PaddingAfterSeconds
	}
	req := models.CreateTimeBlockRecordingRequest{
		ProfileID: profileID, ChannelID: payload.ChannelID, TvgID: payload.TvgID,
		ChannelName: payload.ChannelName, Title: payload.Title, Description: payload.Description,
		SourceURL: payload.SourceURL, Start: payload.Start, Stop: payload.Stop,
		PaddingBeforeSeconds: before, PaddingAfterSeconds: after,
	}
	recording, err := h.service.CreateTimeBlock(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(recording)
}

func (h *RecordingsHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	recordingID := strings.TrimSpace(mux.Vars(r)["recordingID"])
	recording, err := h.service.Get(recordingID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, recordings.ErrRecordingNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if !auth.IsMaster(r) {
		if _, ok := h.requireProfileOwnership(w, r, recording.UserID); !ok {
			return
		}
	}
	if err := h.service.Cancel(recordingID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type updateRecordingPaddingPayload struct {
	PaddingBeforeSeconds *int `json:"paddingBeforeSeconds,omitempty"`
	PaddingAfterSeconds  *int `json:"paddingAfterSeconds,omitempty"`
}

// UpdatePadding changes a scheduled (or, padding after only, running) recording's padding.
func (h *RecordingsHandler) UpdatePadding(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	var payload updateRecordingPaddingPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if payload.PaddingBeforeSeconds == nil && payload.PaddingAfterSeconds == nil {
		http.Error(w, "paddingBeforeSeconds or paddingAfterSeconds is required", http.StatusBadRequest)
		return
	}
	recordingID := strings.TrimSpace(mux.Vars(r)["recordingID"])
	recording, err := h.service.Get(recordingID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, recordings.ErrRecordingNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if !auth.IsMaster(r) {
		if _, ok := h.requireProfileOwnership(w, r, recording.UserID); !ok {
			return
		}
	}
	updated, err := h.service.UpdatePadding(recordingID, payload.PaddingBeforeSeconds, payload.PaddingAfterSeconds)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, recordings.ErrRecordingNotFound):
			status = http.StatusNotFound
		case errors.Is(err, recordings.ErrRecordingFinished), errors.Is(err, recordings.ErrRecordingStarted):
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(updated)
}

func (h *RecordingsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	recordingID := strings.TrimSpace(mux.Vars(r)["recordingID"])
	recording, err := h.service.Get(recordingID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, recordings.ErrRecordingNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if !auth.IsMaster(r) {
		if _, ok := h.requireProfileOwnership(w, r, recording.UserID); !ok {
			return
		}
	}
	if err := h.service.Delete(recordingID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *RecordingsHandler) Stream(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "recordings service unavailable", http.StatusServiceUnavailable)
		return
	}
	recordingID := strings.TrimSpace(mux.Vars(r)["recordingID"])
	recording, err := h.service.Get(recordingID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, recordings.ErrRecordingNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	if !auth.IsMaster(r) {
		if _, ok := h.requireProfileOwnership(w, r, recording.UserID); !ok {
			return
		}
	}
	switch recording.Status {
	case models.RecordingStatusCompleted,
		models.RecordingStatusRunning,
		models.RecordingStatusCancelled,
		models.RecordingStatusFailed:
	default:
		http.Error(w, "recording is not ready for playback", http.StatusConflict)
		return
	}
	outputPath := strings.TrimSpace(recording.OutputPath)
	if outputPath == "" {
		http.Error(w, "recording file unavailable", http.StatusNotFound)
		return
	}
	info, statErr := os.Stat(outputPath)
	if statErr != nil || info.IsDir() {
		http.Error(w, "recording file unavailable", http.StatusNotFound)
		return
	}

	var trackedWriter http.ResponseWriter = w
	streamRequest := r
	if r.Method == http.MethodGet {
		tracker := GetStreamTracker()
		accountID := h.accountIDForProfile(recording.UserID)
		streamCtx, cancelStream := context.WithCancel(r.Context())
		defer cancelStream()
		streamRequest = r.WithContext(streamCtx)
		trackingRequest := h.requestWithRecordingStreamMetadata(streamRequest, recording)
		streamID, bytesCounter, activityCounter := tracker.StartStreamWithAccount(trackingRequest, outputPath, info.Size(), 0, 0, accountID)
		tracker.SetStreamCancel(streamID, cancelStream)
		defer tracker.EndStream(streamID)
		trackedWriter = &trackingWriter{
			ResponseWriter:  w,
			counter:         bytesCounter,
			activityCounter: activityCounter,
		}
	}

	filename := filepath.Base(outputPath)
	if strings.EqualFold(filepath.Ext(filename), ".ts") {
		trackedWriter.Header().Set("Content-Type", "video/mp2t")
	}
	trackedWriter.Header().Set("Content-Disposition", buildInlineContentDisposition(filename))
	if rangeHeader := strings.TrimSpace(streamRequest.Header.Get("Range")); rangeHeader != "" {
		diagnosticWriter := &recordingRangeDiagnosticWriter{ResponseWriter: trackedWriter}
		trackedWriter = diagnosticWriter
		defer func() {
			log.Printf("[recordings] range response id=%s status=%d request=%q contentRange=%q contentLength=%q acceptRanges=%q fileSize=%d bytesWritten=%d",
				recordingID, diagnosticWriter.statusCode(), rangeHeader,
				diagnosticWriter.Header().Get("Content-Range"),
				diagnosticWriter.Header().Get("Content-Length"),
				diagnosticWriter.Header().Get("Accept-Ranges"),
				info.Size(), diagnosticWriter.bytesWritten)
		}()
	}
	if recording.Status == models.RecordingStatusRunning && streamRequest.URL.Query().Get("seekable") == "estimate" {
		log.Printf("[recordings] streaming running recording id=%s mode=estimate range=%q path=%s", recordingID, strings.TrimSpace(streamRequest.Header.Get("Range")), outputPath)
		if err := h.streamGrowingRecordingEstimated(trackedWriter, streamRequest, *recording, outputPath); err != nil && !errors.Is(err, streamRequest.Context().Err()) {
			log.Printf("[recordings] estimated stream id=%s: %v", recordingID, err)
		}
		return
	}
	if recording.Status == models.RecordingStatusRunning {
		rangeHeader := strings.TrimSpace(streamRequest.Header.Get("Range"))
		log.Printf("[recordings] streaming running recording id=%s mode=growing range=%q path=%s", recordingID, rangeHeader, outputPath)
		if err := h.streamGrowingRecording(trackedWriter, streamRequest, recordingID, outputPath); err != nil && !errors.Is(err, streamRequest.Context().Err()) {
			http.Error(trackedWriter, "failed to stream recording", http.StatusInternalServerError)
		}
		return
	}
	log.Printf("[recordings] streaming recording id=%s mode=file status=%s path=%s", recordingID, recording.Status, outputPath)
	http.ServeFile(trackedWriter, streamRequest, outputPath)
}

type recordingRangeDiagnosticWriter struct {
	http.ResponseWriter
	status       int
	bytesWritten int64
}

func (w *recordingRangeDiagnosticWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *recordingRangeDiagnosticWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
