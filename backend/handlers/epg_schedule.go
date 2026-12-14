package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/models"
)

// GetChannelSchedule returns the full day schedule for a channel.
// GET /api/live/epg/channel/{id}?date=2024-01-15
func (h *EPGHandler) GetChannelSchedule(w http.ResponseWriter, r *http.Request) {
	if h.epgService == nil {
		http.Error(w, `{"error":"EPG service not available"}`, http.StatusServiceUnavailable)
		return
	}
	xmltvOn := h.resolveEPGEnabled(r, h.epgService.IsEnabled())
	if !xmltvOn && !h.stremioEventsOn(r) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"channelId":"","programs":[]}`))
		return
	}

	// Extract channel ID from path
	path := r.URL.Path
	parts := strings.Split(path, "/")
	if len(parts) < 5 {
		http.Error(w, `{"error":"missing channel ID"}`, http.StatusBadRequest)
		return
	}
	channelID := parts[len(parts)-1]

	// Parse date (default to today)
	date := time.Now().UTC()
	if dateParam := r.URL.Query().Get("date"); dateParam != "" {
		if parsed, err := time.Parse("2006-01-02", dateParam); err == nil {
			date = parsed
		}
	}

	offset := h.getEPGTimeOffset(r)

	// For channel schedule, query with shifted window to find correct stored programs
	year, month, day := date.Date()
	queryStart := time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Add(-offset)
	queryEnd := queryStart.Add(24 * time.Hour)
	if allowed, accessErr := filterEPGChannelIDs(r, h.cfgManager, h.liveChannels, []string{channelID}); accessErr != nil || len(allowed) == 0 {
		http.Error(w, "channel not available", http.StatusNotFound)
		return
	}
	var programs []models.EPGProgram
	if xmltvOn {
		programs = h.epgService.GetSchedule(channelID, queryStart, queryEnd)
	}
	if len(programs) == 0 {
		programs = h.stremioEventPrograms([]string{channelID}, queryStart, queryEnd)[channelID]
	}

	if offset != 0 {
		for i := range programs {
			programs[i] = applyOffsetToProgram(programs[i], offset)
		}
	}

	response := struct {
		ChannelID string        `json:"channelId"`
		Date      string        `json:"date"`
		Programs  []interface{} `json:"programs"`
	}{
		ChannelID: channelID,
		Date:      date.Format("2006-01-02"),
		Programs:  make([]interface{}, len(programs)),
	}
	for i, p := range programs {
		response.Programs[i] = p
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("[epg] GetChannelSchedule JSON encode error: %v", err)
	}
}

// GetStatus returns the current EPG service status.
// GET /api/live/epg/status
func (h *EPGHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	if h.epgService == nil {
		http.Error(w, `{"error":"EPG service not available"}`, http.StatusServiceUnavailable)
		return
	}

	status := h.epgService.GetStatus()
	status.Enabled = h.resolveEPGEnabled(r, status.Enabled) || h.stremioEventsOn(r)
	profileID := r.URL.Query().Get("profileId")
	if h.cfgManager != nil {
		if settings, err := h.cfgManager.Load(); err == nil {
			summary := summarizeEPGGuideConfig(&settings)
			log.Printf("[epg] status profileId=%q enabled=%v refreshing=%v channels=%d programs=%d sourceCount=%d lastErrorSet=%v globalEnabled=%v globalXMLTVConfigured=%v globalSources=%d globalEnabledSources=%d sourceEPGConfigured=%d sourceEPGEnabled=%d xtreamConfigured=%v epgTaskCount=%d",
				profileID,
				status.Enabled,
				status.Refreshing,
				status.ChannelCount,
				status.ProgramCount,
				status.SourceCount,
				status.LastError != "",
				summary.globalEnabled,
				summary.globalXMLTVConfigured,
				summary.globalSourceCount,
				summary.globalEnabledSources,
				summary.sourceEPGConfigured,
				summary.sourceEPGEnabled,
				summary.xtreamConfigured,
				summary.taskCount,
			)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(status); err != nil {
		log.Printf("[epg] GetStatus JSON encode error: %v", err)
	}
}

// Refresh triggers a manual EPG refresh.
// POST /api/live/epg/refresh
func (h *EPGHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	if h.epgService == nil {
		http.Error(w, `{"error":"EPG service not available"}`, http.StatusServiceUnavailable)
		return
	}

	// Run refresh in background with independent context (not tied to HTTP request)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := h.epgService.Refresh(ctx); err != nil {
			log.Printf("[epg] refresh error: %v", err)
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte(`{"status":"refresh started"}`))
}

// Options handles CORS preflight requests.
func (h *EPGHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// parseIntParam is a helper to parse integer query parameters.
func parseIntParam(s string, out *int) (string, error) {
	var v int
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s, err
	}
	*out = v
	return s, nil
}

// stremioEventPrograms returns synthetic guide entries for Stremio sports
// event channels (see live_stremio_events.go); nil when unavailable.
func (h *EPGHandler) stremioEventPrograms(ids []string, start, end time.Time) map[string][]models.EPGProgram {
	provider, ok := h.liveChannels.(stremioEventProgramProvider)
	if !ok || len(ids) == 0 {
		return nil
	}
	return provider.StremioEventPrograms(ids, start, end)
}

// fillSchedulesFromStremioEvents adds event entries for channels the guide
// has nothing for.
func (h *EPGHandler) fillSchedulesFromStremioEvents(schedules map[string][]models.EPGProgram, ids []string, start, end time.Time) {
	var missing []string
	for _, id := range ids {
		if len(schedules[id]) == 0 {
			missing = append(missing, id)
		}
	}
	for id, programs := range h.stremioEventPrograms(missing, start, end) {
		schedules[id] = programs
	}
}

// fillNowPlayingFromStremioEvents fills current/next for channels the guide
// has nothing for. now is already shifted into stored (UTC) time.
func (h *EPGHandler) fillNowPlayingFromStremioEvents(result []models.EPGNowPlaying, now time.Time) {
	var missing []string
	for _, item := range result {
		if item.Current == nil && item.Next == nil {
			missing = append(missing, item.ChannelID)
		}
	}
	events := h.stremioEventPrograms(missing, now, now.Add(24*time.Hour))
	if len(events) == 0 {
		return
	}
	for i := range result {
		programs := events[result[i].ChannelID]
		if len(programs) == 0 {
			continue
		}
		p := programs[0]
		if p.Start.After(now) {
			result[i].Next = &p
		} else {
			result[i].Current = &p
		}
	}
}

// stremioEventsOn reports whether Stremio event entries should be served even
// with no XMLTV guide configured. A profile that explicitly turned its guide
// off still gets none.
func (h *EPGHandler) stremioEventsOn(r *http.Request) bool {
	provider, ok := h.liveChannels.(stremioEventProgramProvider)
	if !ok || !provider.HasStremioEvents() {
		return false
	}
	profileID := r.URL.Query().Get("profileId")
	if profileID != "" && h.userSettingsSvc != nil {
		if us, err := h.userSettingsSvc.Get(profileID); err == nil && us != nil && us.LiveTV.EPG != nil && us.LiveTV.EPG.Enabled != nil {
			return *us.LiveTV.EPG.Enabled
		}
	}
	return true
}
