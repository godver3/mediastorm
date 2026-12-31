package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/indexer"
	"novastream/services/playback"
	"novastream/utils/filter"
)

// createEpisodeResolverAndLookupAbsoluteEp fetches series metadata, creates an episode resolver,
// and looks up the absolute episode number for the target episode if not already set.
// Returns the episode resolver and an updated targetEpisode (with AbsoluteEpisodeNumber set if found).
func (h *PrequeueHandler) createEpisodeResolverAndLookupAbsoluteEp(ctx context.Context, titleID, titleName string, year int, imdbID string, targetEpisode *models.EpisodeReference) *SeriesMetadataResult {
	hasExplicitNumbering := targetEpisode != nil && targetEpisode.Numbering != nil
	result := &SeriesMetadataResult{
		TargetEpisode: targetEpisode,
	}

	if h.metadataSvc == nil {
		return result
	}

	// Build query using available identifiers
	query := models.SeriesDetailsQuery{
		TitleID: titleID,
		Name:    titleName,
		Year:    year,
		IMDBID:  imdbID,
	}

	if targetEpisode != nil && targetEpisode.Numbering != nil {
		query.SeasonType = targetEpisode.Numbering.Ordering
	}
	// Fetch series details from metadata service
	details, err := h.metadataSvc.SeriesDetails(ctx, query)
	if err != nil {
		log.Printf("[prequeue] Failed to get series details for episode resolver: %v", err)
		return result
	}

	if details == nil {
		log.Printf("[prequeue] No series details available")
		return result
	}

	// Populate year from metadata
	if details.Title.Year > 0 {
		result.Year = details.Title.Year
	}
	result.IMDBID = strings.TrimSpace(details.Title.IMDBID)
	result.TVDBID = details.Title.TVDBID
	result.CountryCode = strings.TrimSpace(details.Title.CountryCode)
	seriesTitle := withOriginalLanguage(ctx, h.metadataSvc, &details.Title)
	result.OriginalLanguage = seriesTitle.OriginalLanguage
	targetSeason := 0
	if targetEpisode != nil {
		targetSeason = targetEpisode.SeasonNumber
	}
	result.RuntimeMinutes = typicalEpisodeRuntime(details.Seasons, targetSeason)

	// Check if this is a daily show from the metadata
	result.IsDaily = details.Title.IsDaily
	if result.IsDaily {
		log.Printf("[prequeue] Series %q is a daily show (talk show, news, etc.) - will use date-based matching", details.Title.Name)
	}

	// Check if this is anime content from the genres
	if logAnimeDecision("", seriesTitle) {
		result.IsAnime = true
		log.Printf("[prequeue] Series %q is anime (genres=%v originalName=%q language=%q timezone=%q) - will wait for all scrapers including Nyaa",
			details.Title.Name, details.Title.Genres, details.Title.OriginalName, seriesTitle.OriginalLanguage, details.Title.AirsTimezone)
	}

	// Never hydrate coordinates from a different provider/order after fallback.
	if targetEpisode != nil {
		if targetEpisode.Numbering != nil && !models.SameEpisodeNumbering(targetEpisode.Numbering, details.Numbering) {
			return result
		}
		copy := *targetEpisode
		copy.Numbering = details.Numbering
		targetEpisode = &copy
		result.TargetEpisode = targetEpisode
	}
	if len(details.Seasons) == 0 {
		log.Printf("[prequeue] No season data available for episode resolver")
		return result
	}

	// Build season -> episode count map AND lookup absolute episode number and air date
	seasonCounts := make(map[int]int)
	seasonNames := make(map[int]string)
	var foundAbsoluteEp int
	var foundAirDate string
	var foundCanonicalEpisode *models.SeriesEpisode
	for _, season := range details.Seasons {
		// Skip specials (season 0) unless explicitly included
		if season.Number > 0 {
			// Use EpisodeCount if available, otherwise count episodes
			count := season.EpisodeCount
			if count == 0 {
				count = len(season.Episodes)
			}
			seasonCounts[season.Number] = count
			seasonNames[season.Number] = season.Name
		}

		// Look for the target episode's data if not already set
		if targetEpisode != nil && season.Number == targetEpisode.SeasonNumber {
			for _, ep := range season.Episodes {
				if ep.EpisodeNumber == targetEpisode.EpisodeNumber {
					epCopy := ep
					foundCanonicalEpisode = &epCopy
					// Keep the provider value as a fallback. Release-style numbering is
					// derived below after all positive-season counts are available.
					if ep.AbsoluteEpisodeNumber > 0 {
						foundAbsoluteEp = ep.AbsoluteEpisodeNumber
						log.Printf("[prequeue] Found absolute episode number %d for S%02dE%02d from TVDB",
							foundAbsoluteEp, targetEpisode.SeasonNumber, targetEpisode.EpisodeNumber)
					}
					// Get air date for daily shows (AiredDate field in SeriesEpisode)
					if ep.AiredDate != "" {
						foundAirDate = ep.AiredDate
						log.Printf("[prequeue] Found air date %s for S%02dE%02d from TVDB",
							foundAirDate, targetEpisode.SeasonNumber, targetEpisode.EpisodeNumber)
					}
					break
				}
			}
		}
	}

	if !hasExplicitNumbering && targetEpisode != nil && foundCanonicalEpisode == nil && targetEpisode.AbsoluteEpisodeNumber == 0 && targetEpisode.EpisodeNumber > 0 {
		for _, season := range details.Seasons {
			for _, ep := range season.Episodes {
				if ep.AbsoluteEpisodeNumber == targetEpisode.EpisodeNumber {
					epCopy := ep
					foundCanonicalEpisode = &epCopy
					foundAbsoluteEp = ep.AbsoluteEpisodeNumber
					foundAirDate = ep.AiredDate
					log.Printf("[prequeue] Normalized legacy absolute episode S%02dE%02d to S%02dE%02d (abs: %d) from TVDB",
						targetEpisode.SeasonNumber, targetEpisode.EpisodeNumber, ep.SeasonNumber, ep.EpisodeNumber, ep.AbsoluteEpisodeNumber)
					break
				}
			}
			if foundCanonicalEpisode != nil {
				break
			}
		}
	}

	// Update targetEpisode with canonical season/episode and absolute number if found
	if foundCanonicalEpisode != nil && targetEpisode != nil {
		result.EpisodeReleased = models.SeriesEpisodeHasAired(*foundCanonicalEpisode, time.Now())
		providerAbsoluteEp := foundAbsoluteEp
		if providerAbsoluteEp == 0 {
			providerAbsoluteEp = targetEpisode.AbsoluteEpisodeNumber
		}
		if releaseAbsolute := releaseAbsoluteEpisodeNumber(details.Seasons, *foundCanonicalEpisode); releaseAbsolute > 0 {
			foundAbsoluteEp = releaseAbsolute
			if providerAbsoluteEp > 0 && providerAbsoluteEp != releaseAbsolute {
				log.Printf("[prequeue] Using release-style absolute episode %d for S%02dE%02d instead of provider absolute %d",
					releaseAbsolute, foundCanonicalEpisode.SeasonNumber, foundCanonicalEpisode.EpisodeNumber, providerAbsoluteEp)
			}
		} else if foundAbsoluteEp == 0 && targetEpisode.AbsoluteEpisodeNumber == 0 {
			foundAbsoluteEp = inferAbsoluteEpisodeNumber(details.Seasons, *foundCanonicalEpisode)
			if foundAbsoluteEp > 0 {
				log.Printf("[prequeue] Inferred absolute episode number %d for S%02dE%02d from adjacent TVDB episodes",
					foundAbsoluteEp, foundCanonicalEpisode.SeasonNumber, foundCanonicalEpisode.EpisodeNumber)
			}
		}
		// Create a copy to avoid modifying the original
		updatedEpisode := &models.EpisodeReference{
			Numbering:             details.Numbering,
			SeasonNumber:          foundCanonicalEpisode.SeasonNumber,
			EpisodeNumber:         foundCanonicalEpisode.EpisodeNumber,
			AbsoluteEpisodeNumber: foundAbsoluteEp,
			EpisodeID:             foundCanonicalEpisode.ID,
			TvdbID:                strconv.FormatInt(foundCanonicalEpisode.TVDBID, 10),
			Title:                 foundCanonicalEpisode.Name,
			Overview:              foundCanonicalEpisode.Overview,
			RuntimeMinutes:        foundCanonicalEpisode.Runtime,
			AirDate:               foundCanonicalEpisode.AiredDate,
			WatchedAt:             targetEpisode.WatchedAt,
		}
		if updatedEpisode.AbsoluteEpisodeNumber == 0 {
			updatedEpisode.AbsoluteEpisodeNumber = targetEpisode.AbsoluteEpisodeNumber
		}
		result.TargetEpisode = updatedEpisode
	}

	if result.TargetEpisode != nil {
		result.SeasonPremiereYear = models.SeriesSeasonPremiereYear(details.Seasons, result.TargetEpisode.SeasonNumber)
	}

	if foundCanonicalEpisode != nil {
		result.EpisodeTitle = foundCanonicalEpisode.Name
	}
	// Set the air date for daily show matching
	if foundAirDate != "" {
		result.TargetAirDate = foundAirDate
		if len(foundAirDate) >= 4 {
			if airYear, err := strconv.Atoi(foundAirDate[:4]); err == nil && airYear > 0 {
				result.EpisodeAirYear = airYear
			}
		}
	}

	if len(seasonCounts) == 0 {
		log.Printf("[prequeue] No valid seasons found for episode resolver")
		return result
	}

	result.EpisodeResolver = filter.NewSeriesEpisodeResolver(seasonCounts).WithSeasonNames(seasonNames)
	return result
}

// inferAbsoluteEpisodeNumber uses known absolute numbers in the target season as
// anchors. Providers can publish a newly aired episode before TVDB fills its
// absoluteEpisodeNumber field, while adjacent episodes already establish the
// season's absolute numbering offset.
func inferAbsoluteEpisodeNumber(seasons []models.SeriesSeason, target models.SeriesEpisode) int {
	inferred := 0
	for _, season := range seasons {
		if season.Number != target.SeasonNumber {
			continue
		}
		for _, episode := range season.Episodes {
			if episode.AbsoluteEpisodeNumber <= 0 || episode.EpisodeNumber <= 0 {
				continue
			}
			candidate := episode.AbsoluteEpisodeNumber + target.EpisodeNumber - episode.EpisodeNumber
			if candidate <= 0 {
				continue
			}
			if inferred != 0 && inferred != candidate {
				return 0
			}
			inferred = candidate
		}
		break
	}
	return inferred
}

// LibraryCopyFinder finds the profile's copy of a catalog title (an episode
// for a series) in a local library; nil when it has none.
type LibraryCopyFinder func(r *http.Request, profileID string, q LibraryCopyQuery) (*LibraryCopy, error)

// SetLibraryCopies lets titles a local library has play from there.
func (h *PrequeueHandler) SetLibraryCopies(find LibraryCopyFinder) {
	h.libraryCopies = find
}

// libraryCopyFor returns the profile's library copy of the requested title,
// nil when it has none or the server always searches.
func (h *PrequeueHandler) libraryCopyFor(r *http.Request, req playback.PrequeueRequest, mediaType, titleName string, targetEpisode *models.EpisodeReference) *LibraryCopy {
	if h.libraryCopies == nil || h.configManager == nil {
		return nil
	}
	if settings, err := h.configManager.Load(); err != nil || settings.QualityPresets.IgnoreLibraryCopies {
		return nil
	}
	q := LibraryCopyQuery{MediaType: mediaType, TitleID: req.TitleID, Title: titleName, Year: req.Year, IMDBID: req.ImdbID, TMDBID: req.TmdbID, TVDBID: req.TvdbID}
	if mediaType == "series" || mediaType == "tv" || mediaType == "show" {
		q.MediaType = "series"
		if targetEpisode == nil || alternateOrdering(targetEpisode.Numbering) {
			// Library files are named in the aired order: an episode
			// numbered in another one (DVD, absolute) is not looked up.
			return nil
		}
		q.Season, q.Episode, q.Absolute = targetEpisode.SeasonNumber, targetEpisode.EpisodeNumber, targetEpisode.AbsoluteEpisodeNumber
	}
	found, err := h.libraryCopies(r, req.UserID, q)
	if err != nil {
		log.Printf("[prequeue] Library copy lookup for title=%s failed: %v", req.TitleID, err)
		return nil
	}
	return found
}

// titleHasLibraryCopy reports whether the profile's libraries have any copy
// of the title: for a series, any of its episodes.
func (h *PrequeueHandler) titleHasLibraryCopy(r *http.Request, req playback.PrequeueRequest, mediaType, titleName string) bool {
	if h.libraryCopies == nil || h.configManager == nil {
		return false
	}
	if settings, err := h.configManager.Load(); err != nil || settings.QualityPresets.IgnoreLibraryCopies {
		return false
	}
	q := LibraryCopyQuery{MediaType: mediaType, TitleID: req.TitleID, Title: titleName, Year: req.Year, IMDBID: req.ImdbID, TMDBID: req.TmdbID, TVDBID: req.TvdbID}
	if mediaType == "series" || mediaType == "tv" || mediaType == "show" {
		q.MediaType = "series" // no episode: the series' files
	}
	found, err := h.libraryCopies(r, req.UserID, q)
	return err == nil && found != nil
}

// alternateOrdering reports whether an episode is numbered in an ordering
// other than the series' default (aired) one.
func alternateOrdering(n *models.EpisodeNumbering) bool {
	if n == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(n.Ordering)) {
	case "", "default", "official", "aired":
		return false
	}
	return true
}

// titleHasPresetPick reports whether a preset picked earlier for the title on
// the device still applies, as the search decides (a deleted preset, one no
// longer offered or for the other app does not): then it searches instead of
// playing the library copy.
func (h *PrequeueHandler) titleHasPresetPick(userID, clientID, titleID, mediaType string) bool {
	if h.titlePresets == nil {
		return false
	}
	if h.indexerSvc != nil && h.configManager != nil {
		settings, err := h.configManager.Load()
		if err != nil {
			return false
		}
		sel := h.indexerSvc.SelectQualityPreset(indexer.SearchOptions{TitleID: titleID, UserID: userID, ClientID: clientID, MediaType: mediaType}, settings)
		return sel.Source == "title"
	}
	id, err := h.titlePresets.TitlePreset(context.Background(), userID, clientID, titleID)
	return err == nil && strings.TrimSpace(id) != ""
}

// startLibraryPrequeue answers a prequeue with the title's library copy: no
// search, the file is prepared (probe, tracks, HLS) like a resolved stream.
// When the copy is an NZB file whose release is gone from Usenet, search
// prepares a stream for the entry instead.
func (h *PrequeueHandler) startLibraryPrequeue(w http.ResponseWriter, req playback.PrequeueRequest, clientID, mediaType, titleName string, targetEpisode *models.EpisodeReference, settingsScopeKey string, copy *LibraryCopy, search func(prequeueID string)) {
	scope := settingsScopeKey + "|library"
	// The same file being prepared or ready (two clients, or a details page
	// and Play) is shared, not replaced under the one polling it.
	if existing, ok := h.store.GetByTitleUserScopeForPlayback(req.TitleID, req.UserID, scope); ok && existing.LibraryItem != "" && existing.LibraryItem == copy.Version &&
		prequeueEpisodeMatches(targetEpisode, existing.TargetEpisode) && (existing.Status == playback.PrequeueStatusReady || isPrequeueInProgress(existing.Status)) {
		resp := playback.PrequeueResponse{PrequeueID: existing.ID, TargetEpisode: existing.TargetEpisode, Status: existing.Status}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	}
	entry, _ := h.store.CreateScoped(req.TitleID, titleName, req.UserID, mediaType, req.Year, targetEpisode, req.Reason, scope)
	h.store.Update(entry.ID, func(e *playback.PrequeueEntry) { e.LibraryItem, e.LibraryCopy = copy.Version, true })
	h.latencyTracker.NotePrequeueRequested(entry.ID, req.TitleID, req.UserID, titleName, mediaType)
	h.latencyTracker.NotePrequeueMetadata(entry.ID, req.ImdbID, req.Year)
	if h.prewarmSvc != nil {
		h.prewarmSvc.AdoptEntry(entry.ID)
	}
	log.Printf("[prequeue] Playing title=%s user=%s from library %q: %s", req.TitleID, req.UserID, copy.LibraryName, copy.Name)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		h.store.SetCancelFunc(entry.ID, cancel)
		start := time.Now()
		choice, err := h.resolveLibraryCopy(ctx, entry.ID, mediaType, targetEpisode, copy)
		if err != nil {
			log.Printf("[prequeue] Library copy %q of title=%s does not play: %v", copy.Name, req.TitleID, err)
			if errors.Is(ctx.Err(), context.Canceled) { // replaced or given up
				h.failPrequeue(entry.ID, err.Error())
				return
			}
			h.store.UpdateWorker(entry.ID, func(e *playback.PrequeueEntry) { e.LibraryCopy = false })
			search(entry.ID)
			return
		}
		h.completePrequeue(ctx, entry.ID, req.TitleID, req.UserID, clientID, req.StartOffset, req.SkipHLS, start, start, choice)
	}()
	resp := playback.PrequeueResponse{PrequeueID: entry.ID, TargetEpisode: targetEpisode, Status: playback.PrequeueStatusQueued}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// errPrewarmLibraryCopy: a scheduled pre-warm skipped a title a local library
// has (the prewarm service counts it as skipped, not failed).
var errPrewarmLibraryCopy = playback.ErrPrequeueLibraryCopy
