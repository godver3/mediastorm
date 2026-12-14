package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"novastream/internal/ytdlp"
	"novastream/models"
)

// GetCuratedListWithOptions lets imported lists render base/cached artwork
// without waiting for optional image requests across the whole list.
//
// Enrichment runs detached from ctx (bounded by curatedEnrichmentTimeout and
// shared by concurrent requests for the same page), so a client that gives up
// still leaves the page and its titles cached for the next request.
func (s *Service) GetCuratedListWithOptions(ctx context.Context, items []CuratedItem, label string, opts ShelfLoadOptions) ([]models.TrendingItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.DeferArtwork {
		ctx = withDeferredShelfArtwork(ctx)
	}
	rawCacheID := s.curatedListCacheID(items)
	if cached, ok := s.cachedCuratedList(ctx, rawCacheID, label); ok {
		return applyCuratedCatalogMetadata(cached, items), nil
	}
	flightKey := rawCacheID
	if opts.DeferArtwork {
		flightKey += ":deferred-artwork"
	}
	results, err := s.detachedCuratedEnrichment(ctx, flightKey, func(workCtx context.Context) ([]models.TrendingItem, error) {
		return s.enrichCuratedList(workCtx, items, label, rawCacheID)
	})
	if err != nil {
		return nil, err
	}
	return applyCuratedCatalogMetadata(results, items), nil
}

// curatedEnrichmentTimeout bounds a detached curated-list enrichment pass.
const curatedEnrichmentTimeout = 4 * time.Minute

// curatedEnrichments holds in-flight detached passes, keyed by cache
// directory plus page identity so language-scoped services stay separate.
var curatedEnrichments sync.Map

// detachedCuratedEnrichment runs fetch once per key on a context that keeps
// the caller's values but not its cancellation. Waiters receive private
// copies and may leave early without stopping the pass.
func (s *Service) detachedCuratedEnrichment(ctx context.Context, key string, fetch func(context.Context) ([]models.TrendingItem, error)) ([]models.TrendingItem, error) {
	flightKey := s.cache.dir + ":" + key
	call := &cachedFetchInflightResult{done: make(chan struct{})}
	if actual, loaded := curatedEnrichments.LoadOrStore(flightKey, call); loaded {
		call = actual.(*cachedFetchInflightResult)
	} else {
		go func() {
			defer curatedEnrichments.Delete(flightKey)
			defer close(call.done)
			workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), curatedEnrichmentTimeout)
			defer cancel()
			results, err := fetch(workCtx)
			call.err = err
			if err == nil {
				call.value, call.err = json.Marshal(results)
			}
		}()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		var results []models.TrendingItem
		if err := json.Unmarshal(call.value.([]byte), &results); err != nil {
			return nil, err
		}
		return results, nil
	}
}

// completedTitleCacheKey keys one fully enriched curated-list title, so the
// same title on other lists, other pages and interrupted passes is reused.
func (s *Service) completedTitleCacheKey(item CuratedItem) string {
	raw := curatedRaw(item, 0)
	return cacheKey("curated-title", "v1", s.client.language, raw.MediaType, customListItemTitleID(raw, raw.MediaType))
}

// cachedCompletedTitle returns a completed title for item. Catalog-supplied
// metadata is applied by the caller; cached titles hold provider data only.
func (s *Service) cachedCompletedTitle(item CuratedItem) (models.Title, bool) {
	var title models.Title
	if ok, _ := s.cache.get(s.completedTitleCacheKey(item), &title); ok && title.Poster != nil {
		return title, true
	}
	return models.Title{}, false
}

// storeCompletedTitle persists a completed title under the item's identity
// and, when enrichment resolved more IDs, under those identities too.
func (s *Service) storeCompletedTitle(item CuratedItem, title models.Title) {
	if title.Poster == nil {
		return
	}
	keys := map[string]struct{}{s.completedTitleCacheKey(item): {}}
	if title.IMDBID != "" {
		keys[s.completedTitleCacheKey(CuratedItem{IMDBID: title.IMDBID, MediaType: title.MediaType})] = struct{}{}
	}
	if title.TMDBID > 0 {
		keys[s.completedTitleCacheKey(CuratedItem{TMDBID: title.TMDBID, MediaType: title.MediaType})] = struct{}{}
	}
	for key := range keys {
		_ = s.cache.set(key, title)
	}
}

func curatedIdentity(mediaType, imdbID string, tmdbID, tvdbID int64, title string, year int) string {
	switch {
	case imdbID != "":
		return "imdb:" + imdbID
	case tmdbID > 0:
		return fmt.Sprintf("tmdb:%s:%d", mediaType, tmdbID)
	case tvdbID > 0:
		return fmt.Sprintf("tvdb:%s:%d", mediaType, tvdbID)
	default:
		return fmt.Sprintf("title:%s:%d", strings.ToLower(strings.TrimSpace(title)), year)
	}
}

// enrichCuratedList is the uncached body of GetCuratedListWithOptions.
func (s *Service) enrichCuratedList(ctx context.Context, items []CuratedItem, label, rawCacheID string) ([]models.TrendingItem, error) {
	// Convert CuratedItems into mdblistItems for the shared enrichment pipeline.
	// Items may arrive identified only by TMDB ID (e.g. Letterboxd RSS) or TVDB
	// ID (e.g. Simkl); thread those IDs through and resolve a stable IMDB ID
	// when one is missing so the enrichment pipeline and cache key behave the
	// same as for IMDB-keyed MDBList lists. Titles completed earlier (on any
	// list) skip both resolution and enrichment.
	mdbItems := make([]mdblistItem, len(items))
	identities := make([]string, len(items))
	completed := make([]*models.Title, len(items))
	var resolveWG sync.WaitGroup
	resolveSlots := make(chan struct{}, 6)
	for i, ci := range items {
		resolveWG.Add(1)
		go func(i int, ci CuratedItem) {
			defer resolveWG.Done()
			mediaType := curatedItemMediaType(ci.MediaType)
			if title, ok := s.cachedCompletedTitle(ci); ok {
				completed[i] = &title
				imdbID := ci.IMDBID
				if imdbID == "" {
					imdbID = title.IMDBID
				}
				identities[i] = curatedIdentity(mediaType, imdbID, firstPositive(ci.TMDBID, title.TMDBID), ci.TVDBID, ci.Title, ci.Year)
				return
			}
			select {
			case resolveSlots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-resolveSlots }()

			tmdbID := ci.TMDBID
			if tmdbID <= 0 && ci.IMDBID == "" && ci.TVDBID <= 0 && mediaType == "movie" && strings.TrimSpace(ci.Title) != "" {
				tmdbID = s.resolveTMDBMovieByTitleYear(ctx, ci.Title, ci.Year)
			}
			imdbID := ci.IMDBID
			if imdbID == "" && tmdbID > 0 {
				tmdbMediaType := "movie"
				if mediaType == "series" {
					tmdbMediaType = "tv"
				}
				imdbID = s.getIMDBIDForTMDB(ctx, tmdbMediaType, tmdbID)
			}

			item := mdblistItem{
				Rank:        i,
				IMDBID:      imdbID,
				Title:       ci.Title,
				ReleaseYear: ci.Year,
				MediaType:   ci.MediaType,
			}
			if tmdbID > 0 {
				item.TMDBID = &tmdbID
			}
			if ci.TVDBID > 0 {
				tvdb := ci.TVDBID
				item.TVDBID = &tvdb
			}
			mdbItems[i] = item

			// Build a per-item identity for the cache key that never collapses to
			// an empty string (which would collide across distinct TMDB-only lists).
			identities[i] = curatedIdentity(mediaType, imdbID, tmdbID, ci.TVDBID, ci.Title, ci.Year)
		}(i, ci)
	}
	resolveWG.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Preserve source order in the cache key. Ranked Stremio/curated catalogs can
	// reorder the same identities without changing their membership.
	orderedIdentities := strings.Join(identities, ",")
	cacheID := cacheKey("curated", "v10", orderedIdentities, s.client.language)

	if cached, ok := s.cachedCuratedList(ctx, cacheID, label); ok {
		if rawCacheID != cacheID {
			_ = s.cache.set(rawCacheID, cached)
		}
		return cached, nil
	}

	// Register progress tracking
	progressID := "curated-list:" + label
	cleanup := s.startProgressTask(progressID, label, "enriching", len(mdbItems))
	defer cleanup()

	sem := make(chan struct{}, foregroundCustomListEnrichConcurrency)
	var wg sync.WaitGroup
	results := make([]models.TrendingItem, len(mdbItems))

	for i, item := range mdbItems {
		if completed[i] != nil {
			title := *completed[i]
			// Popularity encodes this list's rank, not the list it was cached from.
			title.Popularity = float64(100 - i)
			results[i] = models.TrendingItem{Rank: i, Title: title}
			s.incrementProgress(progressID)
			continue
		}
		wg.Add(1)
		go func(idx int, it mdblistItem) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			results[idx] = s.enrichCustomListItem(ctx, it, false)
			if ctx.Err() == nil {
				// Saved per title as it finishes, so an interrupted pass keeps
				// the work done so far.
				s.storeCompletedTitle(items[idx], results[idx].Title)
			}
			s.incrementProgress(progressID)
		}(i, item)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.enrichShelfArtwork(ctx, results, customListShelfArtworkLimit)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Re-save fresh titles with the artwork pass applied.
	for i := range results {
		if completed[i] == nil {
			s.storeCompletedTitle(items[i], results[i].Title)
		}
	}
	s.finalizeTrendingReleaseStatuses(results)

	// Cache results
	if len(results) > 0 {
		_ = s.cache.set(cacheID, results)
		if rawCacheID != cacheID {
			_ = s.cache.set(rawCacheID, results)
		}
		log.Printf("[metadata] cached %d enriched items for curated list %q", len(results), label)
	}

	return results, nil
}

func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// applyCuratedCatalogMetadata overlays metadata a catalog (a Stremio add-on)
// supplies for its own items: its artwork, name, description and genres win
// over provider data, and its IMDb rating fills a missing IMDb rating.
// results[i] corresponds to items[i]; cached lists hold provider data only,
// so another catalog's artwork never leaks through shared caches.
func applyCuratedCatalogMetadata(results []models.TrendingItem, items []CuratedItem) []models.TrendingItem {
	if len(results) != len(items) {
		return results
	}
	for i := range items {
		if items[i].CatalogMetadata {
			applyCatalogMetadataToTitle(&results[i].Title, items[i])
		}
	}
	return results
}

func applyCatalogMetadataToTitle(title *models.Title, item CuratedItem) {
	if name := strings.TrimSpace(item.Title); name != "" {
		title.Name = name
	}
	if poster := strings.TrimSpace(item.PosterURL); poster != "" {
		title.Poster = &models.Image{URL: poster, Type: "poster"}
	}
	if backdrop := strings.TrimSpace(item.BackdropURL); backdrop != "" {
		title.Backdrop = &models.Image{URL: backdrop, Type: "backdrop"}
	}
	if overview := strings.TrimSpace(item.Overview); overview != "" {
		title.Overview = overview
	}
	if len(item.Genres) > 0 {
		title.Genres = append([]string(nil), item.Genres...)
	}
	if item.IMDBRating > 0 {
		for _, rating := range title.Ratings {
			if rating.Source == "imdb" {
				return
			}
		}
		title.Ratings = append(title.Ratings, models.Rating{Source: "imdb", Value: item.IMDBRating, Max: 10})
	}
}

// ytdlpCookiesPath returns the path to the yt-dlp cookies file if it exists, or empty string.
func (s *Service) ytdlpCookiesPath() string {
	p := filepath.Join(s.cacheDir, "yt-dlp-cookies.txt")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// ExtractTrailerStreamURL uses yt-dlp to extract a direct stream URL from a YouTube video.
// The extracted URL is an MP4 that can be played directly by video players.
func (s *Service) ExtractTrailerStreamURL(ctx context.Context, videoURL string) (string, error) {
	// Check cache first (URLs are temporary but cache uses standard TTL)
	// v2: Use format 18 (combined H.264+AAC MP4) instead of HLS
	cacheID := cacheKey("trailer-stream-v2", videoURL)
	var cached string
	if ok, _ := s.cache.get(cacheID, &cached); ok && cached != "" {
		log.Printf("[metadata] trailer stream cache hit for %s", videoURL)
		return cached, nil
	}

	// Try to find yt-dlp binary
	ytdlpPath := "/usr/local/bin/yt-dlp"
	if _, err := exec.LookPath(ytdlpPath); err != nil {
		// Fall back to PATH lookup
		ytdlpPath = "yt-dlp"
		if _, err := exec.LookPath(ytdlpPath); err != nil {
			return "", fmt.Errorf("yt-dlp not found in system")
		}
	}

	// Build yt-dlp command to extract stream URL
	// -g: Get URL only (don't download)
	// --format: Prefer format 18 (360p combined H.264+AAC MP4) for best iOS compatibility
	// Format 18 is a self-contained MP4 that doesn't need merging and works natively on iOS
	args := []string{
		"-g",
		"--format", "18/22/best[ext=mp4][height<=720]/best[height<=720]/best",
		"--no-warnings",
		"--no-playlist",
	}
	if cookiesPath := s.ytdlpCookiesPath(); cookiesPath != "" {
		args = append(args, "--cookies", cookiesPath)
	}
	args = ytdlp.AppendProxyArgs(args, s.ytdlpProxyURL())
	args = append(args, videoURL)

	cmd := exec.CommandContext(ctx, ytdlpPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	log.Printf("[metadata] extracting trailer stream URL with yt-dlp")

	if err := cmd.Run(); err != nil {
		stderrStr := strings.TrimSpace(stderr.String())
		log.Printf("[metadata] yt-dlp failed: %v, stderr: %s", err, stderrStr)
		return "", fmt.Errorf("failed to extract stream URL: %s", stderrStr)
	}

	streamURL := strings.TrimSpace(stdout.String())
	if streamURL == "" {
		return "", fmt.Errorf("no stream URL extracted")
	}

	// If multiple URLs returned (video + audio), take the first one
	lines := strings.Split(streamURL, "\n")
	streamURL = strings.TrimSpace(lines[0])

	log.Printf("[metadata] extracted trailer stream URL for %s", videoURL)

	// Cache the result
	_ = s.cache.set(cacheID, streamURL)

	return streamURL, nil
}

// StreamTrailer proxies a YouTube video to the provided writer (without range support).
func (s *Service) StreamTrailer(ctx context.Context, videoURL string, w io.Writer) error {
	return s.StreamTrailerWithRange(ctx, videoURL, "", w)
}
