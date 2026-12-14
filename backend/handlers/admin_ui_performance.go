package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"time"

	"novastream/models"
)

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
