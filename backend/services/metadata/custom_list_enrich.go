package metadata

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"

	"novastream/models"
)

// enrichCustomListItem enriches a single mdblistItem into a full TrendingItem.
// Within each item, TVDB extended + translations calls are parallelized.
func (s *Service) enrichCustomListItem(ctx context.Context, item mdblistItem, liteMovieEnrichment bool) models.TrendingItem {
	mediaType := mdblistItemMediaType(item)

	title := models.Title{
		ID:         customListItemTitleID(item, mediaType),
		Name:       item.Title,
		Year:       item.ReleaseYear,
		Language:   s.client.language,
		MediaType:  mediaType,
		Popularity: float64(100 - item.Rank),
	}
	if mediaType == "movie" {
		title.Status = models.MovieReleaseStatusUnknown
	} else if mediaType == "series" {
		title.Status = models.SeriesReleaseStatusFromDate(seriesTitleAirDateFallback(title))
	}

	if item.IMDBID != "" {
		title.IMDBID = item.IMDBID
	}
	if item.TMDBID != nil && *item.TMDBID > 0 {
		title.TMDBID = *item.TMDBID
	}
	if item.TVDBID != nil && *item.TVDBID > 0 {
		title.TVDBID = *item.TVDBID
	}
	applyCustomListSourceMetadata(&title, item)

	var found bool
	gotTranslatedOverview := false
	tmdbTried := false

	// Try TVDB ID from MDBList first
	if item.TVDBID != nil && *item.TVDBID > 0 {
		tvdbID := *item.TVDBID
		if mediaType == "movie" {
			// Parallel: extended (includes name/overview/artwork) + translations
			var ext tvdbMovieExtendedData
			var extErr error
			var trans *tvdbSeriesTranslation

			var innerWg sync.WaitGroup
			innerWg.Add(2)
			go func() {
				defer innerWg.Done()
				ext, extErr = s.cachedMovieExtended(tvdbID, []string{"artwork"})
			}()
			go func() {
				defer innerWg.Done()
				trans, _ = s.cachedMovieTranslations(tvdbID, s.client.language)
			}()
			innerWg.Wait()

			if extErr == nil {
				title.TVDBID = tvdbID
				title.ID = fmt.Sprintf("tvdb:movie:%d", tvdbID)
				title.Name = ext.Name
				title.Overview = ext.Overview
				found = true
				applyTVDBMovieExtendedMetadata(&title, ext)

				if trans != nil {
					if trans.Name != "" {
						title.Name = trans.Name
					}
					if trans.Overview != "" {
						title.Overview = trans.Overview
						gotTranslatedOverview = true
					}
				}
			}
		} else {
			// Parallel: extended (includes name/overview/artwork/status) + translations
			var ext tvdbSeriesExtendedData
			var extErr error
			var trans *tvdbSeriesTranslation

			var innerWg sync.WaitGroup
			innerWg.Add(2)
			go func() {
				defer innerWg.Done()
				ext, extErr = s.cachedSeriesExtended(tvdbID, []string{"artworks"})
			}()
			go func() {
				defer innerWg.Done()
				trans, _ = s.cachedSeriesTranslations(tvdbID, s.client.language)
			}()
			innerWg.Wait()

			if extErr == nil {
				title.TVDBID = tvdbID
				title.ID = fmt.Sprintf("tvdb:series:%d", tvdbID)
				title.Overview = ext.Overview
				title.LifecycleStatus = strings.TrimSpace(ext.Status.Name)
				title.Status = seriesReleaseStatusFromTVDBExtended(ext, title)
				applyTVDBSeriesReleaseDate(&title, ext)
				found = true
				applyTVDBArtworks(&title, ext.Artworks)

				if trans != nil {
					if trans.Name != "" {
						title.Name = trans.Name
					}
					if trans.Overview != "" {
						title.Overview = trans.Overview
					}
				}
			}
		}
	}

	// Items carrying a TMDB or IMDb ID resolve through TMDB directly; the TVDB
	// title searches below are reserved for items with neither ID.
	if !found && (title.TMDBID > 0 || strings.TrimSpace(title.IMDBID) != "") && s.tmdb != nil && s.tmdb.isConfigured() {
		tmdbTried = true
		found = s.enrichTitleFromTMDB(ctx, &title)
	}

	// Fallback: search TVDB by title/year if no TVDB ID or direct lookup failed
	if !found && s.client.isConfigured() {
		remoteID := item.IMDBID
		if mediaType == "movie" {
			searchResults, err := s.searchTVDBMovie(item.Title, item.ReleaseYear, remoteID)
			if err != nil {
				log.Printf("[metadata] custom list movie tvdb search error title=%q year=%d imdbId=%q err=%v", item.Title, item.ReleaseYear, item.IMDBID, err)
			} else if len(searchResults) == 0 {
				log.Printf("[metadata] custom list movie tvdb search returned 0 results title=%q year=%d imdbId=%q", item.Title, item.ReleaseYear, item.IMDBID)
				if item.ReleaseYear > 0 {
					log.Printf("[metadata] custom list movie tvdb search retrying without year title=%q imdbId=%q", item.Title, item.IMDBID)
					searchResults, err = s.searchTVDBMovie(item.Title, 0, remoteID)
					if err != nil {
						log.Printf("[metadata] custom list movie tvdb search (no year) error title=%q imdbId=%q err=%v", item.Title, item.IMDBID, err)
					} else if len(searchResults) > 0 {
						log.Printf("[metadata] custom list movie tvdb search (no year) found %d results title=%q imdbId=%q", len(searchResults), item.Title, item.IMDBID)
					}
				}
			}
			if err == nil && len(searchResults) > 0 {
				result, ok := selectCustomListTVDBSearchResult(item, searchResults)
				if !ok {
					log.Printf("[metadata] custom list movie tvdb search rejected nonmatching results title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, searchResults[0].Name)
				} else if result.TVDBID == "" {
					log.Printf("[metadata] custom list movie tvdb search result has no tvdb_id title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, result.Name)
				} else if tvdbID, err := strconv.ParseInt(result.TVDBID, 10, 64); err != nil {
					log.Printf("[metadata] custom list movie tvdb search result has invalid tvdb_id title=%q year=%d tvdbId=%q err=%v", item.Title, item.ReleaseYear, result.TVDBID, err)
				} else {
					title.TVDBID = tvdbID
					title.ID = fmt.Sprintf("tvdb:movie:%d", tvdbID)
					if img := newTVDBImage(result.ImageURL, "poster", 0, 0); img != nil {
						title.Poster = img
					}
					if ext, err := s.cachedMovieExtended(tvdbID, []string{"artwork"}); err == nil {
						applyTVDBMovieExtendedMetadata(&title, ext)
						applyTVDBRemoteIDs(&title, ext.RemoteIDs)
					}
					if result.Overview != "" {
						title.Overview = result.Overview
					}
					// Use translated name/overview from search result if available
					lang3 := s.client.language
					if len(result.Translations) > 0 && lang3 != "" && lang3 != "eng" {
						if v := strings.TrimSpace(result.Translations[lang3]); v != "" {
							title.Name = v
						}
					}
					if result.Overviews != nil && lang3 != "" && lang3 != "eng" && result.Overviews[lang3] != "" {
						title.Overview = result.Overviews[lang3]
						gotTranslatedOverview = true
					}
					// Fetch translations for the user's language (authoritative)
					if trans, err := s.cachedMovieTranslations(tvdbID, s.client.language); err == nil && trans != nil {
						if trans.Name != "" {
							title.Name = trans.Name
						}
						if trans.Overview != "" {
							title.Overview = trans.Overview
							gotTranslatedOverview = true
						}
					}
					found = true
				}
			}
		} else {
			searchResults, err := s.searchTVDBSeries(item.Title, item.ReleaseYear, remoteID)
			if err != nil {
				log.Printf("[metadata] custom list series tvdb search error title=%q year=%d imdbId=%q err=%v", item.Title, item.ReleaseYear, item.IMDBID, err)
			} else if len(searchResults) == 0 {
				log.Printf("[metadata] custom list series tvdb search returned 0 results title=%q year=%d imdbId=%q", item.Title, item.ReleaseYear, item.IMDBID)
				if item.ReleaseYear > 0 {
					log.Printf("[metadata] custom list series tvdb search retrying without year title=%q imdbId=%q", item.Title, item.IMDBID)
					searchResults, err = s.searchTVDBSeries(item.Title, 0, remoteID)
					if err != nil {
						log.Printf("[metadata] custom list series tvdb search (no year) error title=%q imdbId=%q err=%v", item.Title, item.IMDBID, err)
					} else if len(searchResults) > 0 {
						log.Printf("[metadata] custom list series tvdb search (no year) found %d results title=%q imdbId=%q", len(searchResults), item.Title, item.IMDBID)
					}
				}
			}
			if err == nil && len(searchResults) > 0 {
				result, ok := selectCustomListTVDBSearchResult(item, searchResults)
				if !ok {
					log.Printf("[metadata] custom list series tvdb search rejected nonmatching results title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, searchResults[0].Name)
				} else if result.TVDBID == "" {
					log.Printf("[metadata] custom list series tvdb search result has no tvdb_id title=%q year=%d imdbId=%q firstResultName=%q", item.Title, item.ReleaseYear, item.IMDBID, result.Name)
				} else if tvdbID, err := strconv.ParseInt(result.TVDBID, 10, 64); err != nil {
					log.Printf("[metadata] custom list series tvdb search result has invalid tvdb_id title=%q year=%d tvdbId=%q err=%v", item.Title, item.ReleaseYear, result.TVDBID, err)
				} else {
					title.TVDBID = tvdbID
					title.ID = fmt.Sprintf("tvdb:series:%d", tvdbID)
					if img := newTVDBImage(result.ImageURL, "poster", 0, 0); img != nil {
						title.Poster = img
					}
					if ext, err := s.cachedSeriesExtended(tvdbID, []string{"artworks"}); err == nil {
						applyTVDBArtworks(&title, ext.Artworks)
						applyTVDBRemoteIDs(&title, ext.RemoteIDs)
						if strings.TrimSpace(title.LifecycleStatus) == "" {
							title.LifecycleStatus = strings.TrimSpace(ext.Status.Name)
						}
						title.Status = seriesReleaseStatusFromTVDBExtended(ext, title)
						applyTVDBSeriesReleaseDate(&title, ext)
					}
					if result.Overview != "" {
						title.Overview = result.Overview
					}
					// Use translated name/overview from search result if available
					lang3 := s.client.language
					if len(result.Translations) > 0 && lang3 != "" && lang3 != "eng" {
						if v := strings.TrimSpace(result.Translations[lang3]); v != "" {
							title.Name = v
						}
					}
					if result.Overviews != nil && lang3 != "" && lang3 != "eng" && result.Overviews[lang3] != "" {
						title.Overview = result.Overviews[lang3]
					}
					// Fetch translations for the user's language (authoritative)
					if trans, err := s.cachedSeriesTranslations(tvdbID, s.client.language); err == nil && trans != nil {
						if trans.Name != "" {
							title.Name = trans.Name
						}
						if trans.Overview != "" {
							title.Overview = trans.Overview
						}
					}
					found = true
				}
			}
		}
	}

	if !found {
		if !tmdbTried && s.enrichTitleFromTMDB(ctx, &title) {
			found = true
		} else {
			log.Printf("[metadata] no metadata match for custom list item title=%q year=%d type=%s imdbId=%q", item.Title, item.ReleaseYear, mediaType, item.IMDBID)
		}
	}

	// Enrich movies with release data from TMDB (parallel where possible)
	if mediaType == "movie" && !liteMovieEnrichment {
		tmdbID := title.TMDBID
		if tmdbID <= 0 && title.IMDBID != "" {
			if resolved := s.getTMDBIDForIMDB(ctx, title.IMDBID); resolved > 0 {
				tmdbID = resolved
				title.TMDBID = resolved
			}
		}
		if tmdbID > 0 {
			// Run enrichMovieReleases concurrently with the hydration calls.
			// movieDetails() has singleflight dedup so both hydration calls share one HTTP request.
			var (
				customWg       sync.WaitGroup
				relTitle       models.Title // separate copy for releases to avoid data race
				hydroArtTitle  models.Title // separate copy for artwork hydration
				hydroOverview  string
				relOK          bool
				artOK          bool
				overviewFilled bool
			)
			relTitle = title
			hydroArtTitle = title

			customWg.Add(1)
			go func() {
				defer customWg.Done()
				relOK = s.enrichMovieReleases(ctx, &relTitle, tmdbID)
			}()

			customWg.Add(1)
			go func() {
				defer customWg.Done()
				// Hydrate overview from TMDB if TVDB didn't provide translated one
				if !gotTranslatedOverview {
					overviewCopy := title
					s.maybeHydrateOverviewFromTMDB(ctx, &overviewCopy, tmdbID)
					if overviewCopy.Overview != title.Overview {
						hydroOverview = overviewCopy.Overview
						overviewFilled = true
					}
				}
				// Hydrate genres/runtime and clean/text artwork variants from TMDB if missing.
				if len(title.Genres) == 0 || title.RuntimeMinutes == 0 || title.TextPoster == nil || title.TextBackdrop == nil || len(title.Backdrops) == 0 {
					artOK = s.maybeHydrateMovieArtworkFromTMDB(ctx, &hydroArtTitle, models.MovieDetailsQuery{TMDBID: int64(tmdbID)})
				}
			}()

			customWg.Wait()

			// Merge results back into title
			if relOK {
				title.Releases = relTitle.Releases
				title.Certification = relTitle.Certification
				title.Status = relTitle.Status
				title.Releases = relTitle.Releases
				title.HomeRelease = relTitle.HomeRelease
				title.Theatrical = relTitle.Theatrical
			}
			if overviewFilled {
				title.Overview = hydroOverview
			}
			if artOK {
				if title.Poster == nil && hydroArtTitle.Poster != nil {
					title.Poster = hydroArtTitle.Poster
				}
				if title.Backdrop == nil && hydroArtTitle.Backdrop != nil {
					title.Backdrop = hydroArtTitle.Backdrop
				}
				if title.TextBackdrop == nil && hydroArtTitle.TextBackdrop != nil {
					title.TextBackdrop = hydroArtTitle.TextBackdrop
				}
				title.Backdrops = mergeRankedBackdrops(title.Backdrops, hydroArtTitle.Backdrops, title.Backdrop, title.TextBackdrop)
				if title.IMDBID == "" && hydroArtTitle.IMDBID != "" {
					title.IMDBID = hydroArtTitle.IMDBID
				}
				if title.Name == "" && hydroArtTitle.Name != "" {
					title.Name = hydroArtTitle.Name
				}
				if title.Year == 0 && hydroArtTitle.Year > 0 {
					title.Year = hydroArtTitle.Year
				}
				if title.RuntimeMinutes == 0 && hydroArtTitle.RuntimeMinutes > 0 {
					title.RuntimeMinutes = hydroArtTitle.RuntimeMinutes
				}
				if title.Collection == nil && hydroArtTitle.Collection != nil {
					title.Collection = hydroArtTitle.Collection
				}
				if len(title.Genres) == 0 && len(hydroArtTitle.Genres) > 0 {
					title.Genres = hydroArtTitle.Genres
				}
			}
		}
	}

	// Series status already set from cachedSeriesExtended above

	return models.TrendingItem{
		Rank:  item.Rank,
		Title: title,
	}
}

func selectCustomListTVDBSearchResult(item mdblistItem, results []tvdbSearchResult) (tvdbSearchResult, bool) {
	for _, result := range results {
		if customListTVDBSearchResultMatches(item, result) {
			return result, true
		}
	}
	return tvdbSearchResult{}, false
}

func selectMovieDetailsTVDBSearchResult(req models.MovieDetailsQuery, results []tvdbSearchResult) (tvdbSearchResult, bool) {
	item := mdblistItem{
		Title:       req.Name,
		ReleaseYear: req.Year,
		IMDBID:      req.IMDBID,
		MediaType:   "movie",
	}
	return selectCustomListTVDBSearchResult(item, results)
}

func selectIMDBResolutionTVDBSearchResult(title string, year int, results []tvdbSearchResult) (tvdbSearchResult, bool) {
	for _, result := range results {
		if !tvdbSearchResultTitleMatches(title, result) {
			continue
		}
		if year > 0 {
			if resultYear, ok := parseTVDBSearchYear(result.Year); ok && !releaseYearsClose(year, resultYear) {
				continue
			}
		}
		if !tvdbSearchResultHasIMDBID(result) {
			continue
		}
		return result, true
	}
	return tvdbSearchResult{}, false
}

func tvdbSearchResultHasIMDBID(result tvdbSearchResult) bool {
	for _, remote := range result.RemoteIDs {
		if strings.TrimSpace(remote.ID) != "" &&
			strings.Contains(strings.ToLower(strings.TrimSpace(remote.SourceName)), "imdb") {
			return true
		}
	}
	return false
}

func releaseYearsClose(expected, actual int) bool {
	if expected <= 0 || actual <= 0 {
		return true
	}
	difference := expected - actual
	if difference < 0 {
		difference = -difference
	}
	// Movie release years commonly shift by one between announcement,
	// festival, theatrical, and regional metadata records.
	return difference <= 1
}
