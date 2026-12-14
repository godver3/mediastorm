package handlers

import (
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
	"novastream/services/history"
	metadatapkg "novastream/services/metadata"
)

// GetDetailsBundle returns all details-page data in a single response.
func (h *DetailsBundleHandler) GetDetailsBundle(w http.ResponseWriter, r *http.Request) {
	userID, ok := validateDetailsUser(r, h.users)
	if !ok {
		if userID == "" {
			http.Error(w, "user id is required", http.StatusBadRequest)
		} else {
			http.Error(w, "user not found", http.StatusNotFound)
		}
		return
	}

	contentType, titleID, name, imdbID, year, season, tvdbID, tmdbID := parseDetailsRequest(r)
	metadataSvc := h.metadataForUser(userID)

	bundleStart := time.Now()
	resp := DetailsBundleResponse{}
	var mu sync.Mutex
	var wg sync.WaitGroup

	// 1. Series or Movie details — fetch first so we can use the resolved
	// TMDB ID for similar content (the request param may be stale/wrong).
	var resolvedTMDBID int64
	var detailsDone sync.WaitGroup
	detailsDone.Add(1)
	go func() {
		defer detailsDone.Done()
		start := time.Now()
		if contentType == "series" {
			details, err := metadataSvc.SeriesDetails(r.Context(), models.SeriesDetailsQuery{
				TitleID:    titleID,
				Name:       name,
				Year:       year,
				TVDBID:     tvdbID,
				TMDBID:     tmdbID,
				SeasonType: h.resolveSeasonType(r, userID, tvdbID),
			})
			log.Printf("[details-bundle timing] series details: %dms (err=%v)", time.Since(start).Milliseconds(), err)
			if err != nil {
				log.Printf("[details-bundle] series details error: %v", err)
				return
			}
			mu.Lock()
			resp.SeriesDetails = details
			if details != nil && details.Title.TMDBID > 0 {
				resolvedTMDBID = details.Title.TMDBID
			}
			mu.Unlock()
		} else {
			details, err := metadataSvc.MovieDetails(r.Context(), models.MovieDetailsQuery{
				TitleID: titleID,
				Name:    name,
				Year:    year,
				IMDBID:  imdbID,
				TMDBID:  tmdbID,
				TVDBID:  tvdbID,
			})
			log.Printf("[details-bundle timing] movie details: %dms (err=%v)", time.Since(start).Milliseconds(), err)
			if err != nil {
				log.Printf("[details-bundle] movie details error: %v", err)
				return
			}
			mu.Lock()
			resp.MovieDetails = details
			if details != nil && details.TMDBID > 0 {
				resolvedTMDBID = details.TMDBID
			}
			mu.Unlock()
		}
	}()

	// 2. Similar content — starts immediately from the request's TMDB ID so it
	// overlaps the details fetch. Details may resolve a different (correct) TMDB
	// ID, in which case similar is fetched again for that ID. Without a request
	// TMDB ID it waits for details to resolve one.
	wg.Add(1)
	go func() {
		defer wg.Done()

		type similarResult struct {
			titles []models.Title
			err    error
		}
		var speculative chan similarResult
		if tmdbID > 0 {
			speculative = make(chan similarResult, 1)
			go func() {
				titles, err := metadataSvc.Similar(r.Context(), contentType, tmdbID)
				speculative <- similarResult{titles: titles, err: err}
			}()
		}

		start := time.Now()
		detailsDone.Wait()
		mu.Lock()
		similarTMDBID := resolvedTMDBID
		mu.Unlock()
		if similarTMDBID == 0 {
			similarTMDBID = tmdbID
		}
		if similarTMDBID <= 0 {
			return
		}

		var titles []models.Title
		var err error
		if speculative != nil && similarTMDBID == tmdbID {
			result := <-speculative
			titles, err = result.titles, result.err
		} else {
			if tmdbID > 0 {
				log.Printf("[details-bundle] similar: using resolved TMDB ID %d instead of request param %d", similarTMDBID, tmdbID)
			}
			titles, err = metadataSvc.Similar(r.Context(), contentType, similarTMDBID)
		}
		log.Printf("[details-bundle timing] similar: %dms (err=%v)", time.Since(start).Milliseconds(), err)
		if err != nil {
			log.Printf("[details-bundle] similar error: %v", err)
			return
		}
		mu.Lock()
		resp.Similar = slimTitles(titles)
		mu.Unlock()
	}()

	// 3. Trailers
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		trailerResp, err := metadataSvc.Trailers(r.Context(), models.TrailerQuery{
			MediaType:    contentType,
			TitleID:      titleID,
			Name:         name,
			Year:         year,
			IMDBID:       imdbID,
			TMDBID:       tmdbID,
			TVDBID:       tvdbID,
			SeasonNumber: season,
		})
		log.Printf("[details-bundle timing] trailers: %dms (err=%v)", time.Since(start).Milliseconds(), err)
		if err != nil {
			log.Printf("[details-bundle] trailers error: %v", err)
			return
		}
		mu.Lock()
		resp.Trailers = trailerResp
		mu.Unlock()
	}()

	// 4. Content preference
	if titleID != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			pref, err := h.contentPrefs.Get(userID, titleID)
			log.Printf("[details-bundle timing] content preference: %dms (err=%v)", time.Since(start).Milliseconds(), err)
			if err != nil {
				log.Printf("[details-bundle] content preference error: %v", err)
				return
			}
			mu.Lock()
			resp.ContentPreference = pref
			mu.Unlock()
		}()
	}

	// 5. Watch state (series only)
	if contentType == "series" && titleID != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			state, err := h.history.GetSeriesWatchState(userID, titleID)
			log.Printf("[details-bundle timing] watch state: %dms (err=%v)", time.Since(start).Milliseconds(), err)
			if err != nil {
				log.Printf("[details-bundle] watch state error: %v", err)
				return
			}
			mu.Lock()
			resp.WatchState = state
			mu.Unlock()
		}()
	}

	// 6. Playback progress — filtered (after details resolve, below) to just
	// this title's items to avoid sending all 293+ items (113 KB) when only
	// 1–20 are needed.
	var allProgress []models.PlaybackProgress
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		items, err := h.history.ListPlaybackProgress(userID)
		log.Printf("[details-bundle timing] playback progress: %dms (err=%v)", time.Since(start).Milliseconds(), err)
		if err != nil {
			log.Printf("[details-bundle] playback progress error: %v", err)
			return
		}
		mu.Lock()
		allProgress = items
		mu.Unlock()
	}()

	// 7. Watch history (series only) — used server-side to mark watched
	// episodes; the history itself is not sent to the client.
	var watchHistory []models.WatchHistoryItem
	if contentType == "series" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			items, err := h.history.ListWatchHistory(userID)
			log.Printf("[details-bundle timing] watch history: %dms (err=%v)", time.Since(start).Milliseconds(), err)
			if err != nil {
				log.Printf("[details-bundle] watch history error: %v", err)
				return
			}
			mu.Lock()
			watchHistory = items
			mu.Unlock()
		}()
	}

	wg.Wait()
	// detailsDone is always complete here: the similar goroutine waits on it.
	if allProgress != nil {
		resp.PlaybackProgress = filterProgressForTitle(allProgress, titleID, contentType, detailsBundleExternalIDs(resp, imdbID, tvdbID, tmdbID))
	}
	annotateDetailsBundleProgress(&resp, contentType, titleID, imdbID, tvdbID, tmdbID, watchHistory)
	if h.watchlist != nil {
		mediaType := "movie" // the details fetch above treats anything but series as a movie
		if contentType == "series" {
			mediaType = "series"
		}
		inWatchlist := h.watchlist.Contains(userID, mediaType, titleID, detailsBundleExternalIDs(resp, imdbID, tvdbID, tmdbID).asMap())
		resp.InWatchlist = &inWatchlist
	}
	if contentType != "series" && resp.MovieDetails != nil {
		if watchState, ok := h.history.(movieWatchState); ok {
			watched := watchState.IsMovieWatched(userID, titleID, detailsBundleExternalIDs(resp, imdbID, tvdbID, tmdbID).asMap())
			resp.Watched = &watched
		}
	}
	log.Printf("[details-bundle timing] TOTAL: %dms (type=%s, titleId=%s)", time.Since(bundleStart).Milliseconds(), contentType, titleID)

	if h.kidsBlocked(w, r, userID, contentType, titleID, imdbID, tvdbID, tmdbID, resp.SeriesDetails, resp.MovieDetails) {
		return
	}
	if h.kidsGate != nil {
		resp.Similar = h.kidsGate.FilterTitlesForKids(r.Context(), userID, resp.Similar)
	}

	// Ensure nil slices become empty arrays in JSON
	if resp.Similar == nil {
		resp.Similar = []models.Title{}
	}
	if resp.PlaybackProgress == nil {
		resp.PlaybackProgress = []models.PlaybackProgress{}
	}
	if resp.Trailers != nil && resp.Trailers.Trailers == nil {
		resp.Trailers.Trailers = []models.Trailer{}
	}

	writeCompressedJSON(w, r, resp, "details-bundle")
}

// detailsBundleExternalIDs merges the request's provider IDs with those of the
// resolved title, so progress recorded under the resolved provider (e.g. a TMDB
// series ID when the request only carried TVDB) is still matched.
func detailsBundleExternalIDs(resp DetailsBundleResponse, imdbID string, tvdbID, tmdbID int64) titleExternalIDs {
	ext := titleExternalIDs{
		imdb: strings.ToLower(strings.TrimSpace(imdbID)),
		tvdb: nonZeroInt64String(tvdbID),
		tmdb: nonZeroInt64String(tmdbID),
	}
	var resolved *models.Title
	if resp.SeriesDetails != nil {
		resolved = &resp.SeriesDetails.Title
	} else if resp.MovieDetails != nil {
		resolved = resp.MovieDetails
	}
	if resolved != nil {
		if v := strings.ToLower(strings.TrimSpace(resolved.IMDBID)); v != "" {
			ext.imdb = v
		}
		if v := nonZeroInt64String(resolved.TVDBID); v != "" {
			ext.tvdb = v
		}
		if v := nonZeroInt64String(resolved.TMDBID); v != "" {
			ext.tmdb = v
		}
	}
	return ext
}

// annotateDetailsBundleProgress adds the server-computed progress fields to a
// details bundle: `resume` on every playbackProgress row, per-episode
// itemId/watched/resume on series episodes, a merged watchState (resume +
// nextEpisode.itemId), upNextEpisode, and the top-level resume state.
func annotateDetailsBundleProgress(resp *DetailsBundleResponse, contentType, titleID, imdbID string, tvdbID, tmdbID int64, watchHistory []models.WatchHistoryItem) {
	progress := resp.PlaybackProgress
	resp.PlaybackProgress = history.WithProgressResume(progress)

	if contentType != "series" {
		var latest *models.PlaybackProgress
		for i := range progress {
			if progress[i].MediaType != "movie" {
				continue
			}
			if latest == nil || progress[i].UpdatedAt.After(latest.UpdatedAt) {
				latest = &progress[i]
			}
		}
		if latest != nil {
			resp.Resume = history.ProgressResume(*latest)
		} else if resp.MovieDetails != nil {
			resp.Resume = &models.ResumeState{}
		}
		return
	}

	seriesID := titleID
	externalIDs := map[string]string{}
	if imdbID != "" {
		externalIDs["imdb"] = imdbID
	}
	if tvdbID > 0 {
		externalIDs["tvdb"] = strconv.FormatInt(tvdbID, 10)
	}
	if tmdbID > 0 {
		externalIDs["tmdb"] = strconv.FormatInt(tmdbID, 10)
	}
	if resp.SeriesDetails != nil {
		t := resp.SeriesDetails.Title
		if seriesID == "" {
			seriesID = t.ID
		}
		// Resolved metadata IDs beat request params, which may be stale.
		if t.IMDBID != "" {
			externalIDs["imdb"] = t.IMDBID
		}
		if t.TVDBID > 0 {
			externalIDs["tvdb"] = strconv.FormatInt(t.TVDBID, 10)
		}
		if t.TMDBID > 0 {
			externalIDs["tmdb"] = strconv.FormatInt(t.TMDBID, 10)
		}
	}
	idx := history.NewSeriesProgressIndex(seriesID, externalIDs, progress, watchHistory)
	resp.SeriesDetails = idx.AnnotateSeriesDetails(resp.SeriesDetails)

	if resp.WatchState != nil && resp.WatchState.NextEpisode != nil {
		if merged := history.MergeProgressIntoContinueWatching([]models.SeriesWatchState{*resp.WatchState}, progress); len(merged) == 1 {
			resp.WatchState = &merged[0]
		}
	}
	resp.UpNextEpisode = idx.UpNextEpisode(resp.WatchState, resp.SeriesDetails)
	if resp.UpNextEpisode != nil {
		if resume := idx.Resume(resp.UpNextEpisode.SeasonNumber, resp.UpNextEpisode.EpisodeNumber); resume != nil {
			resp.Resume = resume
		} else {
			resp.Resume = &models.ResumeState{}
		}
	}
}

// InteractiveMetadataPriority marks a request's upstream metadata calls as
// interactive, so shared provider rate limiters serve them ahead of queued
// background enrichment. Use it only for routes a person waits on (details).
func InteractiveMetadataPriority(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		next(w, r.WithContext(metadatapkg.WithInteractivePriority(r.Context())))
	}
}

// Options handles CORS preflight for the details-bundle endpoint.
func (h *DetailsBundleHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// slimTitles strips heavy fields from Title objects that aren't needed for
// card rendering (releases, trailers, ratings, credits, collection, etc.).
func slimTitles(titles []models.Title) []models.Title {
	slim := make([]models.Title, len(titles))
	for i, t := range titles {
		slim[i] = models.Title{
			ID:              t.ID,
			Name:            t.Name,
			Overview:        t.Overview,
			Year:            t.Year,
			Poster:          t.Poster,
			TextPoster:      t.TextPoster,
			Backdrop:        t.Backdrop,
			TextBackdrop:    t.TextBackdrop,
			Backdrops:       t.Backdrops,
			MediaType:       t.MediaType,
			TVDBID:          t.TVDBID,
			IMDBID:          t.IMDBID,
			TMDBID:          t.TMDBID,
			Status:          t.Status,
			LifecycleStatus: t.LifecycleStatus,
			Theatrical:      t.Theatrical,
			HomeRelease:     t.HomeRelease,
			ReleaseDate:     t.ReleaseDate,
			Genres:          t.Genres,
		}
	}
	return slim
}

// titleExternalIDs carries the requested title's provider IDs so progress
// recorded under a different series-ID variant can still be matched.
type titleExternalIDs struct {
	imdb string // lowercased
	tvdb string // numeric string, "" when unknown
	tmdb string // numeric string, "" when unknown
}

// asMap returns the known IDs keyed the way external ID maps are elsewhere.
func (ext titleExternalIDs) asMap() map[string]string {
	ids := map[string]string{}
	if ext.imdb != "" {
		ids["imdb"] = ext.imdb
	}
	if ext.tvdb != "" {
		ids["tvdb"] = ext.tvdb
	}
	if ext.tmdb != "" {
		ids["tmdb"] = ext.tmdb
	}
	return ids
}
