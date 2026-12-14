package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/playback"
	"novastream/utils/filter"

	"github.com/gorilla/mux"
)

// prequeuePreferenceBuckets lets the releases the search gave precedence for
// naming the series year (indexer episodeYearPriority: a namesake series or a
// surviving conflicting year) race first. The quality buckets apply within
// them and within the rest, so a higher-quality release of the other series
// cannot win the race.
func prequeuePreferenceBuckets(scored []models.ScoredNZBResult) ([]int, string) {
	var prioritized, rest []int
	for i, result := range scored {
		if result.Attributes["episodeYearPriority"] == "true" {
			prioritized = append(prioritized, i)
		} else {
			rest = append(rest, i)
		}
	}
	if len(prioritized) == 0 || len(rest) == 0 {
		return qualityPreferenceBuckets(scored)
	}
	buckets := make([]int, len(scored))
	pick := func(indexes []int) []models.ScoredNZBResult {
		out := make([]models.ScoredNZBResult, len(indexes))
		for j, i := range indexes {
			out[j] = scored[i]
		}
		return out
	}
	first, criterion := qualityPreferenceBuckets(pick(prioritized))
	for j, i := range prioritized {
		buckets[i] = first[j]
	}
	offset := prequeueBucketCount(first)
	second, restCriterion := qualityPreferenceBuckets(pick(rest))
	for j, i := range rest {
		buckets[i] = offset + second[j]
	}
	if criterion == "" {
		criterion = restCriterion
	}
	return buckets, criterion
}

// qualityPreferenceBuckets is prequeuePreferenceBuckets without the year
// precedence.
func qualityPreferenceBuckets(scored []models.ScoredNZBResult) ([]int, string) {
	buckets := make([]int, len(scored))
	if len(scored) < 2 {
		return buckets, ""
	}
	if presetRanked(scored) {
		return presetPreferenceBuckets(scored)
	}

	criterion := -1
	criterionName := ""
	maxCriteria := 0
	for _, result := range scored {
		if len(result.ScoreBreakdown) > maxCriteria {
			maxCriteria = len(result.ScoreBreakdown)
		}
	}
	for position := 0; position < maxCriteria; position++ {
		name := ""
		firstPoints := 0
		haveFirst := false
		varies := false
		for _, result := range scored {
			if position >= len(result.ScoreBreakdown) {
				continue
			}
			item := result.ScoreBreakdown[position]
			if name == "" {
				name = item.Criterion
			}
			if !haveFirst {
				firstPoints = item.Points
				haveFirst = true
			} else if item.Points != firstPoints {
				varies = true
			}
		}
		if strings.EqualFold(strings.TrimSpace(name), "Service Priority") || !varies {
			continue
		}
		criterion = position
		criterionName = name
		break
	}
	if criterion < 0 {
		return buckets, ""
	}

	// Candidate order can include promotions unrelated to this criterion.
	// Rank distinct scores explicitly so a promoted lower-quality release
	// cannot make its entire preference bucket the first one attempted.
	bucketByPoints := make(map[int]int)
	var scores []int
	for _, result := range scored {
		if criterion >= len(result.ScoreBreakdown) {
			continue
		}
		points := result.ScoreBreakdown[criterion].Points
		if _, ok := bucketByPoints[points]; !ok {
			bucketByPoints[points] = 0
			scores = append(scores, points)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(scores)))
	for bucket, points := range scores {
		bucketByPoints[points] = bucket
	}
	for i, result := range scored {
		if criterion >= len(result.ScoreBreakdown) {
			buckets[i] = len(scores)
			continue
		}
		points := result.ScoreBreakdown[criterion].Points
		buckets[i] = bucketByPoints[points]
	}
	return buckets, criterionName
}

func prequeueBucketCount(buckets []int) int {
	maxBucket := -1
	for _, bucket := range buckets {
		if bucket > maxBucket {
			maxBucket = bucket
		}
	}
	return maxBucket + 1
}

func (h *PrequeueHandler) waitForPlaybackQueue(ctx context.Context, prequeueID string, queueID int64, title string) (*models.PlaybackResolution, error) {
	if h == nil || h.playbackSvc == nil {
		return nil, fmt.Errorf("playback service not configured")
	}
	log.Printf("[prequeue] Waiting for queued playback result queueID=%d title=%q", queueID, title)

	timeout := time.NewTimer(15 * time.Minute)
	defer timeout.Stop()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		status, err := h.playbackSvc.QueueStatus(ctx, queueID)
		if err != nil {
			return nil, err
		}
		if status != nil {
			h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
				e.HealthStatus = status.HealthStatus
				if status.FileSize > 0 {
					e.FileSize = status.FileSize
				}
			})
			if strings.TrimSpace(status.WebDAVPath) != "" {
				log.Printf("[prequeue] Queued playback result ready queueID=%d title=%q path=%q", queueID, title, requestsecurity.URLForLog(status.WebDAVPath))
				return status, nil
			}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return nil, fmt.Errorf("playback queue %d timed out waiting for external usenet engine", queueID)
		case <-ticker.C:
		}
	}
}

// queuedJobAbandoner is implemented by playback services that can cancel an
// external usenet engine job nobody is waiting on any more.
type queuedJobAbandoner interface {
	AbandonQueuedJob(queueID int64)
}

func (h *PrequeueHandler) abandonQueuedJob(queueID int64) {
	if abandoner, ok := h.playbackSvc.(queuedJobAbandoner); ok {
		abandoner.AbandonQueuedJob(queueID)
	}
}

// failPrequeue marks a prequeue as failed
func (h *PrequeueHandler) failPrequeue(prequeueID, errMsg string) {
	log.Printf("[prequeue] Prequeue %s failed: %s", prequeueID, errMsg)
	// Emit a failure sample (complete=false, t0→failure, candidates attached) so
	// the all-candidates-dead path is measurable instead
	// of silently absent from the latency window.
	if h.latencyTracker != nil {
		h.latencyTracker.NotePrequeueFailedSample(prequeueID, errMsg)
	}
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.Status = playback.PrequeueStatusFailed
		e.ProgressStage = "failed"
		e.ProgressDetail = ""
		e.ProgressCurrent = 0
		e.ProgressTotal = 0
		e.Error = errMsg
	})
}

func annotateResultProfile(result *models.NZBResult, userID string) {
	userID = strings.TrimSpace(userID)
	if result == nil || userID == "" {
		return
	}
	if result.Attributes == nil {
		result.Attributes = map[string]string{}
	}
	result.Attributes["profileId"] = userID
}

func annotateResultEpisode(result *models.NZBResult, episode *models.EpisodeReference) {
	if result == nil || episode == nil {
		return
	}

	identity := result.NZBIdentity()
	if identity.MediaType == "series" && identity.CatalogID != "" {
		identity.Season, identity.Episode = episode.SeasonNumber, episode.EpisodeNumber
		if episode.Numbering != nil {
			if episode.Numbering.SeriesID != "" {
				identity.CatalogID = mediaidentity.CanonicalSeriesID(episode.Numbering.SeriesID, nil)
			}
			identity.Ordering = episode.Numbering.Ordering
		}
		*result = result.WithNZBIdentity(identity)
	}

	// Search results may come from the raw-result cache. Clone the attributes so
	// request-specific episode hints do not mutate the cached result shared by
	// other searches.
	attributes := make(map[string]string, len(result.Attributes)+4)
	for key, value := range result.Attributes {
		attributes[key] = value
	}
	result.Attributes = attributes
	// Filtering has already bound a verified source numbering system to this
	// catalog episode. Preserve it through both normal and deferred batches.
	catalogCode := fmt.Sprintf("S%02dE%02d", episode.SeasonNumber, episode.EpisodeNumber)
	if attributes["mappedCatalogEpisode"] == catalogCode && attributes["mappedCatalogNumbering"] == models.EpisodeNumberingKey(episode.Numbering) {
		return
	}
	delete(attributes, "mappedCatalogEpisode")
	delete(attributes, "mappedCatalogNumbering")
	delete(attributes, "episodeMappingSource")
	delete(attributes, "episodeSelectionAliases")

	if episode.SeasonNumber > 0 {
		attributes["targetSeason"] = strconv.Itoa(episode.SeasonNumber)
	}
	if episode.EpisodeNumber > 0 {
		attributes["targetEpisode"] = strconv.Itoa(episode.EpisodeNumber)
	}
	if episode.SeasonNumber > 0 && episode.EpisodeNumber > 0 {
		attributes["targetEpisodeCode"] = fmt.Sprintf("S%02dE%02d", episode.SeasonNumber, episode.EpisodeNumber)
	}
	if episode.AbsoluteEpisodeNumber > 0 {
		attributes["absoluteEpisodeNumber"] = strconv.Itoa(episode.AbsoluteEpisodeNumber)
	}
}

// StartSubtitlesRequest is the request body for starting subtitle extraction
type StartSubtitlesRequest struct {
	StartOffset float64 `json:"startOffset"` // Resume position in seconds
}

// StartSubtitlesResponse is the response with subtitle session info
type StartSubtitlesResponse struct {
	SubtitleSessions map[int]*models.SubtitleSessionInfo `json:"subtitleSessions"`
}

// StartSubtitles starts subtitle extraction for a prequeue with the given offset
// This is called when the user clicks play, after they've chosen resume/start position
func (h *PrequeueHandler) StartSubtitles(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Extract prequeue ID from URL path using gorilla mux
	vars := mux.Vars(r)
	prequeueID := strings.TrimSpace(vars["prequeueID"])
	if prequeueID == "" {
		http.Error(w, "missing prequeue ID", http.StatusBadRequest)
		return
	}
	entry, exists := h.store.Get(prequeueID)
	if !exists || !h.authorizeEntry(w, r, entry) {
		return
	}

	// Parse request body
	var req StartSubtitlesRequest
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
	}

	// Also check query param for startOffset
	if offsetStr := r.URL.Query().Get("startOffset"); offsetStr != "" {
		if offset, err := strconv.ParseFloat(offsetStr, 64); err == nil {
			req.StartOffset = offset
		}
	}

	log.Printf("[prequeue] StartSubtitles called for %s with startOffset=%.3f", prequeueID, req.StartOffset)

	// Subtitle extraction disabled — the player handles subtitles natively.
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(StartSubtitlesResponse{
		SubtitleSessions: make(map[int]*models.SubtitleSessionInfo),
	})
}

// buildSearchQuery builds the search query for a title (same format as frontend)
func (h *PrequeueHandler) buildSearchQuery(titleName, mediaType string, targetEpisode *models.EpisodeReference) string {
	if strings.TrimSpace(titleName) == "" {
		return ""
	}

	// For series, append episode code (matching frontend buildEpisodeQuery format)
	if targetEpisode != nil && targetEpisode.SeasonNumber >= 0 && targetEpisode.EpisodeNumber > 0 {
		return fmt.Sprintf("%s S%sE%s", titleName, padNumber(targetEpisode.SeasonNumber), padNumber(targetEpisode.EpisodeNumber))
	}

	// For movies, just use the title name
	return titleName
}

// padNumber pads a number to 2 digits
func padNumber(n int) string {
	return fmt.Sprintf("%02d", n)
}

// SeriesMetadataResult holds series-specific metadata needed for search and file matching
type SeriesMetadataResult struct {
	EpisodeResolver    *filter.SeriesEpisodeResolver
	TargetEpisode      *models.EpisodeReference
	IsDaily            bool   // True for daily shows (talk shows, news) that use date-based naming
	TargetAirDate      string // Air date from TVDB in YYYY-MM-DD format
	EpisodeAirYear     int    // Year the target episode aired, used to allow later-season year tags
	EpisodeTitle       string // Name of the target episode: languages named in it are not the release's
	SeasonPremiereYear int    // Premiere year of the requested season only.
	EpisodeReleased    bool   // True only when metadata confirms the target episode has aired
	IsAnime            bool   // True for anime content - requires waiting for Nyaa scraper
	Year               int    // Series premiere year from metadata (used when frontend doesn't provide it)
	IMDBID             string // Resolved IMDb ID used by ID-aware search providers
	TVDBID             int64  // Resolved TVDB ID used by structured Newznab TV searches
	CountryCode        string // Original production country used to disambiguate regional remakes
	OriginalLanguage   string // Original spoken language; an audio preference matching it needs no pin
	// RuntimeMinutes is a typical episode runtime of the target's season
	// (quality preset size limits when the episode has none).
	RuntimeMinutes int
}
