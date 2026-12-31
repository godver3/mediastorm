package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"novastream/config"
	"novastream/models"
	"novastream/services/playback"

	"github.com/gorilla/mux"
)

// Prequeue initiates a prequeue request for a title
func (h *PrequeueHandler) Prequeue(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	var req playback.PrequeueRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if strings.TrimSpace(req.TitleID) == "" {
		http.Error(w, "titleId is required", http.StatusBadRequest)
		return
	}

	if strings.TrimSpace(req.UserID) == "" {
		http.Error(w, "userId is required", http.StatusBadRequest)
		return
	}
	if !h.canAccessUser(r, req.UserID) {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}

	mediaType := strings.ToLower(strings.TrimSpace(req.MediaType))
	if mediaType == "" {
		mediaType = "movie"
	}
	if h.kidsTitleGate != nil {
		title := kidsTitleFromQuery(kidsMediaType(mediaType), req.TitleID, req.ImdbID, parseKidsInt64(req.TmdbID), parseKidsInt64(req.TvdbID))
		title.Name, title.Year = strings.TrimSpace(req.TitleName), req.Year
		if !h.kidsTitleGate(r.Context(), req.UserID, title) {
			writeKidsTitleBlocked(w)
			return
		}
	}

	titleName := strings.TrimSpace(req.TitleName)
	if titleName == "" {
		http.Error(w, "titleName is required", http.StatusBadRequest)
		return
	}
	if mediaType == "series" || mediaType == "tv" || mediaType == "show" {
		titleName = normalizePrequeueSeriesTitle(titleName)
	}

	// Canonicalize the title ID so the same show resolves to one prequeue key
	// regardless of which shelf (Continue Watching vs Top Ten/Trending, etc.) it
	// was opened from. Different entry points hand us different provider forms
	// (bare TMDB number, tmdb:tv:N, tvdb:series:N, imdb:ttN); without this the
	// store lookup misses and we needlessly re-resolve a stream we already have.
	if canonical := canonicalPrequeueTitleID(mediaType, req.TitleID, req.ImdbID, req.TmdbID, req.TvdbID); canonical != req.TitleID {
		log.Printf("[prequeue] Canonicalized titleId %q -> %q (imdb=%q tmdb=%q tvdb=%q)", req.TitleID, canonical, req.ImdbID, req.TmdbID, req.TvdbID)
		req.TitleID = canonical
	}

	// Get client ID from request body or header. Reject the "unknown" sentinel
	// (emitted by react-native-device-info's getUniqueId() on unsupported
	// platforms) so a bogus, shared client ID never collapses per-client
	// settings into a single junk scope.
	clientID := normalizeClientID(req.ClientID)
	if clientID == "" {
		clientID = normalizeClientID(r.Header.Get("X-Client-ID"))
	}

	log.Printf("[prequeue] Received request: titleId=%s titleName=%q userId=%s clientId=%s mediaType=%s", req.TitleID, titleName, req.UserID, clientID, mediaType)

	// For series, determine the target episode based on watch history
	var targetEpisode *models.EpisodeReference
	if mediaType == "series" || mediaType == "tv" || mediaType == "show" {
		// If episode was explicitly provided, use it
		if req.SeasonNumber >= 0 && req.EpisodeNumber > 0 {
			targetEpisode = &models.EpisodeReference{
				Numbering:             req.Numbering,
				SeasonNumber:          req.SeasonNumber,
				EpisodeNumber:         req.EpisodeNumber,
				AbsoluteEpisodeNumber: req.AbsoluteEpisodeNumber,
			}
			if req.AbsoluteEpisodeNumber > 0 {
				log.Printf("[prequeue] Using explicit episode S%02dE%02d (abs: %d)", req.SeasonNumber, req.EpisodeNumber, req.AbsoluteEpisodeNumber)
			} else {
				log.Printf("[prequeue] Using explicit episode S%02dE%02d", req.SeasonNumber, req.EpisodeNumber)
			}
		} else if h.historySvc != nil {
			// Try to get next episode from watch history
			watchState, err := h.historySvc.GetSeriesWatchState(req.UserID, req.TitleID)
			if err == nil && watchState != nil && watchState.NextEpisode != nil {
				// Exclude season 0 (specials)
				if watchState.NextEpisode.SeasonNumber > 0 {
					targetEpisode = watchState.NextEpisode
					log.Printf("[prequeue] Using next episode from watch history: S%02dE%02d",
						targetEpisode.SeasonNumber, targetEpisode.EpisodeNumber)
				} else {
					log.Printf("[prequeue] Skipping season 0 episode from watch history")
				}
			}

			// If no next episode, default to S01E01
			if targetEpisode == nil {
				targetEpisode = &models.EpisodeReference{
					SeasonNumber:  1,
					EpisodeNumber: 1,
				}
				log.Printf("[prequeue] Defaulting to S01E01 (no watch history)")
			}
		} else {
			// No history service, default to S01E01
			targetEpisode = &models.EpisodeReference{
				SeasonNumber:  1,
				EpisodeNumber: 1,
			}
			log.Printf("[prequeue] Defaulting to S01E01 (no history service)")
		}
	}

	throughput := adaptiveThroughputFromRequest(r)
	settingsScopeKey, adaptiveCaps := h.prequeueSettingsScope(req.UserID, clientID, req.TitleID, throughput)
	copyVideo := h.videoCopyPolicy(req.CopyVideoCodecs, req.CopyVideoHDR)
	settingsScopeKey = copyVideoScope(settingsScopeKey, copyVideo)
	// A preset asked for by this request (a version picked in a client)
	// ranks differently, so it gets its own prequeue.
	// "Library copy" (config.QualityPresetLocal) is not a ranking: it plays
	// the title from a local library, below.
	wantLibrary := strings.EqualFold(strings.TrimSpace(req.QualityPreset), config.QualityPresetLocal)
	requestedPreset := req.QualityPreset
	if wantLibrary {
		requestedPreset = ""
	}
	qualityPreset := h.requestQualityPreset(r.Context(), req.UserID, mediaType, requestedPreset)
	var libraryCopy *LibraryCopy
	if !req.NoLibraryCopy {
		libraryCopy = h.libraryCopyFor(r, req, mediaType, titleName, targetEpisode)
	}
	// The user picked a stream version, even one the server then rejects:
	// that request searches rather than falling into the library copy.
	pickedStream := strings.TrimSpace(requestedPreset) != ""
	if qualityPreset != "" || wantLibrary {
		if qualityPreset != "" {
			settingsScopeKey += "|preset:" + qualityPreset
		}
		// Picking the library copy clears a preset remembered for the title;
		// picking a preset for a title a library has (any episode of a
		// series, not just this one) keeps it remembered even when it is the
		// default one, so its later playbacks search too.
		keepDefault := false
		if qualityPreset != "" {
			keepDefault = libraryCopy != nil || (!req.NoLibraryCopy && h.titleHasLibraryCopy(r, req, mediaType, titleName))
		}
		pick := titlePresetPick{UserID: req.UserID, ClientID: clientID, TitleID: req.TitleID, MediaType: mediaType,
			Name: titleName, ImdbID: req.ImdbID, Year: req.Year, PresetID: qualityPreset, keepDefault: keepDefault}
		pick.seq = h.titlePresetPicks.take(pick)
		go h.rememberTitlePreset(pick)
	}
	if libraryCopy != nil && !pickedStream && (wantLibrary || !h.titleHasPresetPick(req.UserID, clientID, req.TitleID, mediaType)) {
		h.startLibraryPrequeue(w, req, clientID, mediaType, titleName, targetEpisode, settingsScopeKey, libraryCopy, func(prequeueID string) {
			h.runPrequeueWorker(prequeueID, req.TitleID, titleName, req.ImdbID, mediaType, req.Year, req.UserID, clientID, qualityPreset, throughput, targetEpisode, req.StartOffset, req.SkipHLS, prequeueWorkerInteractive)
		})
		return
	}
	// A stream already prepared without the copy-video restriction
	// (continue watching, another device) serves this client when it plays
	// its video as it is; otherwise the restricted scope resolves its own.
	markedScopeKey := settingsScopeKey
	if baseScopeKey := playback.WithoutCopyVideoScope(settingsScopeKey); baseScopeKey != settingsScopeKey && h.readyEntryPlaysAsCopy(req.TitleID, req.UserID, baseScopeKey, targetEpisode, copyVideo) {
		log.Printf("[prequeue] Ready stream of scope %s plays for this client as it is; using it", baseScopeKey)
		settingsScopeKey = baseScopeKey
	}
	log.Printf("[prequeue] Effective settings scope for title=%s user=%s client=%s: %s", req.TitleID, req.UserID, clientID, settingsScopeKey)

	// Warm references may share settings across profiles, but preparation IDs
	// carry their owner's PIN and source rights. Select the current profile's
	// indexed entry before validating a warmed stream.
	if h.prewarmSvc != nil {
		if warm := h.prewarmSvc.GetWarmScoped(req.TitleID, req.UserID, settingsScopeKey); warm != nil && warm.PrequeueID != "" {
			if warmEntry, ok := h.store.GetByTitleUserScopeForPlayback(req.TitleID, req.UserID, settingsScopeKey); ok && warmEntry.ID == warm.PrequeueID && warmEntry.Status == playback.PrequeueStatusReady && hasReusablePreparation(warmEntry) {
				if !readyEntryFitsAdaptiveCaps(warmEntry, adaptiveCaps) {
					log.Printf("[prequeue] Ignoring pre-warmed entry %s: file size %d exceeds current adaptive throughput cap, resolving fresh",
						warm.PrequeueID, warmEntry.FileSize)
				} else if err := h.validateReadyEntryForReuse(r.Context(), warmEntry); err != nil {
					log.Printf("[prequeue] Ignoring pre-warmed entry %s: stale external stream (%v), resolving fresh",
						warm.PrequeueID, err)
					h.store.Delete(warm.PrequeueID)
				} else {
					if prequeueEpisodeMatches(targetEpisode, warmEntry.TargetEpisode) {
						if req.Reason == playback.ManualPrequeueReason {
							h.store.MakePersistent(warmEntry.ID)
							h.prewarmSvc.AdoptEntry(warmEntry.ID)
							h.prewarmSvc.UpdateFromPrequeue(warmEntry.ID)
						}
						log.Printf("[prequeue] Using pre-warmed entry %s for title=%s user=%s scope=%s", warm.PrequeueID, req.TitleID, req.UserID, settingsScopeKey)
						h.latencyTracker.NotePrequeueRequested(warm.PrequeueID, req.TitleID, req.UserID, titleName, mediaType)
						h.latencyTracker.NotePrequeueMetadata(warm.PrequeueID, req.ImdbID, req.Year)
						// A reused ready entry costs the client no prequeue wait: stamp
						// t1=now so the measured sample is complete (prequeueMs≈0) instead
						// of complete=false with prequeueMs=-1.
						h.latencyTracker.NotePrequeueReady(warm.PrequeueID)
						resp := playback.PrequeueResponse{
							PrequeueID:    warm.PrequeueID,
							TargetEpisode: warmEntry.TargetEpisode,
							Status:        playback.PrequeueStatusReady,
						}
						w.Header().Set("Content-Type", "application/json")
						json.NewEncoder(w).Encode(resp)
						return
					}
					log.Printf("[prequeue] Pre-warmed entry %s episode mismatch (warm=%v, requested=%v), resolving fresh",
						warm.PrequeueID, warmEntry.TargetEpisode, targetEpisode)
				}
			} else {
				log.Printf("[prequeue] Ignoring pre-warmed reference %s: no reusable preparation for the requested profile and settings scope, resolving under current profile", warm.PrequeueID)
			}
		}
	}

	// Check for existing entry in the store (covers both prewarm and regular prequeues).
	if existing, ok := h.store.GetByTitleUserScopeForPlayback(req.TitleID, req.UserID, settingsScopeKey); ok {
		episodeMatch := prequeueEpisodeMatches(targetEpisode, existing.TargetEpisode)
		if !episodeMatch {
			log.Printf("[prequeue] Existing entry %s episode mismatch (cached=%v, requested=%v), resolving fresh",
				existing.ID, existing.TargetEpisode, targetEpisode)
		} else if existing.Status == playback.PrequeueStatusReady {
			if existing.StreamPath != "" && hasReusablePreparation(existing) {
				if !readyEntryFitsAdaptiveCaps(existing, adaptiveCaps) {
					log.Printf("[prequeue] Discarding ready entry %s: file size %d exceeds current adaptive throughput cap, resolving fresh",
						existing.ID, existing.FileSize)
				} else if err := h.validateReadyEntryForReuse(r.Context(), existing); err != nil {
					log.Printf("[prequeue] Discarding ready entry %s: stale external stream (%v), resolving fresh",
						existing.ID, err)
					h.store.Delete(existing.ID)
				} else {
					if req.Reason == playback.ManualPrequeueReason {
						h.store.MakePersistent(existing.ID)
						if h.prewarmSvc != nil {
							h.prewarmSvc.AdoptEntry(existing.ID)
							h.prewarmSvc.UpdateFromPrequeue(existing.ID)
						}
					}
					log.Printf("[prequeue] Reusing existing ready entry %s for title=%s user=%s scope=%s", existing.ID, req.TitleID, req.UserID, settingsScopeKey)
					h.latencyTracker.NotePrequeueRequested(existing.ID, req.TitleID, req.UserID, titleName, mediaType)
					h.latencyTracker.NotePrequeueMetadata(existing.ID, req.ImdbID, req.Year)
					// A reused ready entry costs the client no prequeue wait: stamp
					// t1=now so the measured sample is complete (prequeueMs≈0) instead
					// of complete=false with prequeueMs=-1.
					h.latencyTracker.NotePrequeueReady(existing.ID)
					resp := playback.PrequeueResponse{
						PrequeueID:    existing.ID,
						TargetEpisode: existing.TargetEpisode,
						Status:        playback.PrequeueStatusReady,
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(resp)
					return
				}
			} else {
				log.Printf("[prequeue] Existing ready entry %s missing stream path or reusable preparation metadata, resolving fresh", existing.ID)
			}
		} else if isPrequeueInProgress(existing.Status) {
			if req.Reason == playback.ManualPrequeueReason {
				h.store.MakePersistent(existing.ID)
			}
			log.Printf("[prequeue] Reusing existing in-progress entry %s status=%s for title=%s user=%s scope=%s",
				existing.ID, existing.Status, req.TitleID, req.UserID, settingsScopeKey)
			h.latencyTracker.NotePrequeueRequested(existing.ID, req.TitleID, req.UserID, titleName, mediaType)
			h.latencyTracker.NotePrequeueMetadata(existing.ID, req.ImdbID, req.Year)
			resp := playback.PrequeueResponse{
				PrequeueID:    existing.ID,
				TargetEpisode: existing.TargetEpisode,
				Status:        existing.Status,
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(resp)
			return
		} else {
			log.Printf("[prequeue] Existing entry %s status=%s not reusable, resolving fresh", existing.ID, existing.Status)
		}
	}

	// Nothing ready to reuse: resolve under the restricted scope.
	settingsScopeKey = markedScopeKey
	// Create prequeue entry
	entry, _ := h.store.CreateScoped(req.TitleID, titleName, req.UserID, mediaType, req.Year, targetEpisode, req.Reason, settingsScopeKey)
	h.latencyTracker.NotePrequeueRequested(entry.ID, req.TitleID, req.UserID, titleName, mediaType)
	h.latencyTracker.NotePrequeueMetadata(entry.ID, req.ImdbID, req.Year)

	// Register with prewarm so it keeps the entry alive via dynamic TTL
	if h.prewarmSvc != nil {
		h.prewarmSvc.AdoptEntry(entry.ID)
	}

	// Start background worker with all the info needed for search
	go h.runPrequeueWorker(entry.ID, req.TitleID, titleName, req.ImdbID, mediaType, req.Year, req.UserID, clientID, qualityPreset, throughput, targetEpisode, req.StartOffset, req.SkipHLS, prequeueWorkerInteractive)

	// Return response
	resp := playback.PrequeueResponse{
		PrequeueID:    entry.ID,
		TargetEpisode: targetEpisode,
		Status:        playback.PrequeueStatusQueued,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func normalizePrequeueSeriesTitle(title string) string {
	trimmed := strings.TrimSpace(title)
	cleaned := strings.TrimSpace(seriesDisplayLabelRE.ReplaceAllString(trimmed, ""))
	if cleaned != "" {
		return cleaned
	}
	return trimmed
}

// GetStatus returns the status of a prequeue request
func (h *PrequeueHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	vars := mux.Vars(r)
	prequeueID := strings.TrimSpace(vars["prequeueID"])
	if prequeueID == "" {
		http.Error(w, "prequeueID is required", http.StatusBadRequest)
		return
	}

	entry, exists := h.store.Get(prequeueID)
	if !exists {
		http.Error(w, "prequeue not found or expired", http.StatusNotFound)
		return
	}
	if !h.authorizeEntry(w, r, entry) {
		return
	}

	resp := entry.ToResponse()

	// In demo mode, set displayName to hide actual filenames
	if h.demoMode {
		resp.DisplayName = buildDisplayName(entry.TitleName, entry.Year, entry.TargetEpisode)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

type manualPrequeueStatusResponse struct {
	Prequeued  bool   `json:"prequeued"`
	PrequeueID string `json:"prequeueId,omitempty"`
}

func (h *PrequeueHandler) manualPrequeueEntry(r *http.Request) (*playback.PrequeueEntry, string, bool) {
	query := r.URL.Query()
	userID := strings.TrimSpace(query.Get("userId"))
	titleID := strings.TrimSpace(query.Get("titleId"))
	if userID == "" || titleID == "" || !h.canAccessUser(r, userID) {
		return nil, userID, false
	}
	canonicalID := canonicalPrequeueTitleID(
		query.Get("mediaType"),
		titleID,
		query.Get("imdbId"),
		query.Get("tmdbId"),
		query.Get("tvdbId"),
	)
	for _, entry := range h.store.ListAll() {
		if entry != nil && entry.Persistent && entry.UserID == userID && entry.TitleID == canonicalID {
			return entry, userID, true
		}
	}
	return nil, userID, true
}

// ManualPrequeueStatus reports whether a title is pinned for the requested profile.
func (h *PrequeueHandler) ManualPrequeueStatus(w http.ResponseWriter, r *http.Request) {
	entry, userID, valid := h.manualPrequeueEntry(r)
	if !valid {
		if userID == "" || strings.TrimSpace(r.URL.Query().Get("titleId")) == "" {
			http.Error(w, "userId and titleId are required", http.StatusBadRequest)
			return
		}
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	response := manualPrequeueStatusResponse{Prequeued: entry != nil}
	if entry != nil {
		response.PrequeueID = entry.ID
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// RemoveManualPrequeue removes a persistent prequeue without exposing other profiles' entries.
func (h *PrequeueHandler) RemoveManualPrequeue(w http.ResponseWriter, r *http.Request) {
	entry, userID, valid := h.manualPrequeueEntry(r)
	if !valid {
		if userID == "" || strings.TrimSpace(r.URL.Query().Get("titleId")) == "" {
			http.Error(w, "userId and titleId are required", http.StatusBadRequest)
			return
		}
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	if entry == nil {
		http.Error(w, "manual prequeue not found", http.StatusNotFound)
		return
	}
	h.store.Delete(entry.ID)
	w.WriteHeader(http.StatusNoContent)
}

type adoptMigrationRequest struct {
	StreamPath          string             `json:"streamPath"`
	Result              models.NZBResult   `json:"result"`
	SelectedResultIndex int                `json:"selectedResultIndex"`
	FileSize            int64              `json:"fileSize,omitempty"`
	HealthStatus        string             `json:"healthStatus,omitempty"`
	MigrationCandidates []models.NZBResult `json:"migrationCandidates,omitempty"`
	PassthroughName     string             `json:"passthroughName,omitempty"`
	PassthroughDesc     string             `json:"passthroughDescription,omitempty"`
	ResultAttributes    map[string]string  `json:"resultAttributes,omitempty"`
}
