package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"novastream/config"
	"novastream/models"
	"strconv"
	"time"
)

// executeMDBListHistorySync syncs watch history between MDBList and local.
func (s *Service) executeMDBListHistorySync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	historySvc := s.historyService
	s.mu.RUnlock()

	if historySvc == nil {
		return SyncResult{}, errors.New("history service not configured")
	}

	mdblistAccountID := task.Config["mdblistAccountId"]
	profileID, err := s.resolveTaskProfileID(task)

	if mdblistAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing mdblistAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	syncDirection := task.Config["syncDirection"]
	if syncDirection == "" {
		syncDirection = "mdblist_to_local"
	}
	dryRun := task.Config["dryRun"] == "true"

	// Load settings to get MDBList account
	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}

	mdblistAccount := settings.MDBList.GetAccountByID(mdblistAccountID)
	if mdblistAccount == nil {
		return SyncResult{}, errors.New("MDBList account not found")
	}

	if mdblistAccount.APIKey == "" {
		return SyncResult{}, errors.New("MDBList account has no API key")
	}
	log.Printf("[scheduler] MDBList history configuration task=%q account=%q accountName=%q profile=%q configuredProfile=%q direction=%q dryRun=%v fullSync=%v fullExport=%v",
		task.ID, mdblistAccount.ID, mdblistAccount.Name, profileID, task.Config["profileId"], syncDirection, dryRun,
		task.Config["fullSync"] == "true", task.Config["fullExport"] == "true")

	switch syncDirection {
	case "mdblist_to_local":
		return s.syncMDBListHistoryToLocal(task, mdblistAccount, profileID, dryRun)
	case "local_to_mdblist":
		return s.syncLocalHistoryToMDBList(task, mdblistAccount, profileID, dryRun)
	case "bidirectional":
		// Import first, then export
		importResult, err := s.syncMDBListHistoryToLocal(task, mdblistAccount, profileID, dryRun)
		if err != nil {
			return importResult, err
		}
		exportResult, err := s.syncLocalHistoryToMDBList(task, mdblistAccount, profileID, dryRun)
		if err != nil {
			return combineHistorySyncResults(importResult, exportResult), err
		}
		return combineHistorySyncResults(importResult, exportResult), nil
	default:
		return SyncResult{}, fmt.Errorf("unknown sync direction: %s", syncDirection)
	}
}

// syncMDBListHistoryToLocal imports watch history from MDBList into local.
func (s *Service) syncMDBListHistoryToLocal(task config.ScheduledTask, account *config.MDBListAccount, profileID string, dryRun bool) (SyncResult, error) {
	result := SyncResult{DryRun: dryRun}

	// Determine incremental cursor
	var since string
	if historySyncLastRun(task) != nil {
		since = historySyncLastRun(task).Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	}
	mode := "full"
	if since != "" {
		mode = "incremental"
	}
	lastRun := ""
	if task.LastRunAt != nil {
		lastRun = task.LastRunAt.UTC().Format(time.RFC3339)
	}
	log.Printf("[scheduler] MDBList history import start task=%q account=%q profile=%q mode=%s since=%q previousRun=%q previousStatus=%q dryRun=%v",
		task.ID, account.ID, profileID, mode, since, lastRun, task.LastStatus, dryRun)

	// Keep both pagination and retries bounded, and stop promptly on shutdown.
	parent := s.taskContext()
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	metadataCache := make(map[string]*models.SeriesDetails)
	httpClient := &http.Client{Timeout: 30 * time.Second}
	offset, limit, pages := 0, 500, 0
	totalMovies, totalEpisodes := 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return result, fmt.Errorf("MDBList history import stopped after %d imported items: %w", result.Count, err)
		}
		values := url.Values{"apikey": {account.APIKey}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
		if since != "" {
			values.Set("since", since)
		}
		resp, err := fetchMDBListHistoryPage(ctx, httpClient, "https://api.mdblist.com/sync/watched?"+values.Encode(), task.ID, offset, waitMDBListRetry)
		if err != nil {
			if dryRun {
				return result, err
			}
			return result, fmt.Errorf("%w; %d items imported from completed pages", err, result.Count)
		}
		var page *struct {
			Movies     []json.RawMessage `json:"movies"`
			Episodes   []json.RawMessage `json:"episodes"`
			Shows      []json.RawMessage `json:"shows"`
			Seasons    []json.RawMessage `json:"seasons"`
			Pagination struct {
				HasMore       bool `json:"has_more"`
				TotalMovies   *int `json:"total_movies"`
				TotalEpisodes *int `json:"total_episodes"`
				Limit         int  `json:"limit"`
			} `json:"pagination"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return result, fmt.Errorf("decode MDBList history: %w", decodeErr)
		}
		if page == nil {
			return result, errors.New("MDBList returned null instead of history")
		}
		pages++
		log.Printf("[scheduler] MDBList history page task=%q page=%d offset=%d requestedLimit=%d responseLimit=%d movies=%d episodes=%d shows=%d seasons=%d hasMore=%v apiTotalMovies=%s apiTotalEpisodes=%s",
			task.ID, pages, offset, limit, page.Pagination.Limit, len(page.Movies), len(page.Episodes), len(page.Shows), len(page.Seasons),
			page.Pagination.HasMore, mdblistReportedTotal(page.Pagination.TotalMovies), mdblistReportedTotal(page.Pagination.TotalEpisodes))
		pageResult, importErr := s.importMDBListHistoryPage(ctx, task, profileID, dryRun, page.Movies, page.Episodes, metadataCache)
		result = combineHistorySyncResults(result, pageResult)
		if importErr != nil {
			return result, importErr
		}
		totalMovies += len(page.Movies)
		totalEpisodes += len(page.Episodes)
		log.Printf("[scheduler] MDBList history progress task=%q pages=%d movies=%d episodes=%d imported=%d dryRun=%v", task.ID, pages, totalMovies, totalEpisodes, result.Count, dryRun)
		if !page.Pagination.HasMore {
			break
		}
		// MDBList paginates all four buckets together; use the server's limit,
		// not just the number of movie/episode entries we import.
		step := page.Pagination.Limit
		if step <= 0 {
			step = limit
		}
		if len(page.Movies)+len(page.Episodes)+len(page.Shows)+len(page.Seasons) == 0 {
			return result, fmt.Errorf("MDBList history returned an empty page with has_more=true (offset %d)", offset)
		}
		offset += step
	}
	log.Printf("[scheduler] Fetched %d movies + %d episodes from MDBList watch history (task=%q profile=%q mode=%s pages=%d)", totalMovies, totalEpisodes, task.ID, profileID, mode, pages)
	if totalMovies == 0 && since != "" {
		log.Printf("[scheduler] MDBList history import task=%q: zero movies returned with since=%q; Full sync requests older history without this filter", task.ID, since)
	}
	return result, nil
}

// importMDBListHistoryPage persists each page before requesting the next one.
func (s *Service) importMDBListHistoryPage(ctx context.Context, task config.ScheduledTask, profileID string, dryRun bool, allMovies, allEpisodes []json.RawMessage, metadataCache map[string]*models.SeriesDetails) (SyncResult, error) {
	result := SyncResult{DryRun: dryRun}
	s.mu.RLock()
	historySvc := s.historyService
	s.mu.RUnlock()
	// Convert to WatchHistoryUpdate items
	watched := true
	var updates []models.WatchHistoryUpdate
	parsedMovies, parsedEpisodes := 0, 0
	skippedMalformed, skippedUnwatched, skippedIdentity, skippedCoordinates := 0, 0, 0, 0
	invalidTimestamps := 0

	// Parse movies
	for _, raw := range allMovies {
		var m struct {
			LastWatchedAt string `json:"last_watched_at"`
			Movie         struct {
				Title string `json:"title"`
				Year  int    `json:"year"`
				IDs   struct {
					IMDB string `json:"imdb"`
					TMDB int    `json:"tmdb"`
					TVDB int    `json:"tvdb"`
				} `json:"ids"`
			} `json:"movie"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			skippedMalformed++
			continue
		}

		if m.LastWatchedAt == "" {
			skippedUnwatched++
			continue
		}
		watchedAt, parseErr := time.Parse(time.RFC3339, m.LastWatchedAt)
		if parseErr != nil {
			invalidTimestamps++
		}
		extIDs := make(map[string]string)
		var itemID string
		if m.Movie.IDs.IMDB != "" {
			extIDs["imdb"] = m.Movie.IDs.IMDB
			itemID = m.Movie.IDs.IMDB
		}
		if m.Movie.IDs.TMDB != 0 {
			extIDs["tmdb"] = strconv.Itoa(m.Movie.IDs.TMDB)
			if itemID == "" {
				itemID = strconv.Itoa(m.Movie.IDs.TMDB)
			}
		}
		if itemID == "" {
			skippedIdentity++
			continue
		}
		parsedMovies++

		if dryRun {
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      m.Movie.Title,
				MediaType: "movie",
				ID:        itemID,
			})
			continue
		}

		updates = append(updates, models.WatchHistoryUpdate{
			MediaType:   "movie",
			ItemID:      itemID,
			Name:        m.Movie.Title,
			Year:        m.Movie.Year,
			Watched:     &watched,
			WatchedAt:   watchedAt,
			ExternalIDs: extIDs,
		})
	}

	// Parse episodes
	for _, raw := range allEpisodes {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		var e struct {
			LastWatchedAt string `json:"last_watched_at"`
			Episode       struct {
				Season int    `json:"season"`
				Number int    `json:"number"`
				Name   string `json:"name"`
				Show   struct {
					Title string `json:"title"`
					Year  int    `json:"year"`
					IDs   struct {
						IMDB string `json:"imdb"`
						TMDB int    `json:"tmdb"`
						TVDB int    `json:"tvdb"`
					} `json:"ids"`
				} `json:"show"`
			} `json:"episode"`
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			skippedMalformed++
			continue
		}

		if e.LastWatchedAt == "" {
			skippedUnwatched++
			continue
		}
		if e.Episode.Season < 0 || e.Episode.Number <= 0 {
			skippedCoordinates++
			continue
		}
		watchedAt, parseErr := time.Parse(time.RFC3339, e.LastWatchedAt)
		if parseErr != nil {
			invalidTimestamps++
		}
		extIDs := make(map[string]string)
		var seriesID string

		show := e.Episode.Show
		if show.IDs.TVDB != 0 {
			extIDs["tvdb"] = strconv.Itoa(show.IDs.TVDB)
			seriesID = fmt.Sprintf("tvdb:series:%d", show.IDs.TVDB)
		}
		if show.IDs.TMDB != 0 {
			extIDs["tmdb"] = strconv.Itoa(show.IDs.TMDB)
			if seriesID == "" {
				seriesID = fmt.Sprintf("tmdb:tv:%d", show.IDs.TMDB)
			}
		}
		if show.IDs.IMDB != "" {
			extIDs["imdb"] = show.IDs.IMDB
		}
		if seriesID == "" {
			skippedIdentity++
			continue
		}
		parsedEpisodes++

		absoluteEpisode := 0
		if e.Episode.Number >= 1000 {
			absoluteEpisode = e.Episode.Number
		}
		localSeason, localEpisode, localAbsolute, episodeTitle := s.canonicalizeProviderEpisodeCached(ctx, metadataCache,
			"mdblist", extIDs, nil, e.Episode.Season, e.Episode.Number, absoluteEpisode, e.Episode.Name,
		)
		if localAbsolute > 0 {
			extIDs["absoluteEpisode"] = strconv.Itoa(localAbsolute)
		}
		itemID := fmt.Sprintf("%s:s%02de%02d", seriesID, localSeason, localEpisode)

		if dryRun {
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name:      fmt.Sprintf("%s S%02dE%02d", show.Title, localSeason, localEpisode),
				MediaType: "episode",
				ID:        itemID,
			})
			continue
		}

		updates = append(updates, models.WatchHistoryUpdate{
			MediaType:     "episode",
			ItemID:        itemID,
			Name:          episodeTitle,
			Watched:       &watched,
			WatchedAt:     watchedAt,
			ExternalIDs:   extIDs,
			SeasonNumber:  localSeason,
			EpisodeNumber: localEpisode,
			SeriesID:      seriesID,
			SeriesName:    show.Title,
		})
	}

	log.Printf("[scheduler] MDBList history parsed task=%q profile=%q movies=%d episodes=%d skippedMalformed=%d skippedUnwatched=%d skippedIdentity=%d skippedCoordinates=%d invalidTimestamps=%d dryRun=%v",
		task.ID, profileID, parsedMovies, parsedEpisodes, skippedMalformed, skippedUnwatched, skippedIdentity, skippedCoordinates, invalidTimestamps, dryRun)
	if dryRun {
		result.Count = len(result.ToAdd)
		return result, nil
	}

	if len(updates) > 0 {
		imported, err := historySvc.ImportWatchHistory(profileID, updates)
		if err != nil {
			return result, fmt.Errorf("import watch history: %w", err)
		}
		result.Count = imported
	}
	log.Printf("[scheduler] Imported %d/%d items from MDBList history (task=%q profile=%q movieCandidates=%d episodeCandidates=%d)",
		result.Count, len(updates), task.ID, profileID, parsedMovies, parsedEpisodes)

	return result, nil
}
