package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/demomedia"
	"novastream/services/qualityprofiles"
	"novastream/utils/filter"
)

type SearchOptions struct {
	acquisitionIdentity   models.NZBIdentity
	Numbering             *models.EpisodeNumbering      `json:"numbering,omitempty"`
	TitleID               string                        // Canonical selected title identity; independent of provider stream identity.
	AdaptiveSummary       *models.AdaptiveSearchSummary // Optional request-owned output, populated before presentation limits.
	Query                 string
	Categories            []string
	MaxResults            int
	IMDBID                string
	TVDBID                int64
	AlternateTitles       []string                          // Titles already obtained while hydrating the selected item
	MediaType             string                            // "movie" or "series"
	Year                  int                               // Release year (for movies)
	CountryCode           string                            // Original production country from metadata
	OriginalLanguage      string                            // Original spoken language from metadata
	UserID                string                            // Optional: user ID for per-user filtering settings
	ClientID              string                            // Optional: client ID for per-client filtering settings
	AdaptiveThroughput    *models.AdaptiveThroughputContext // Volatile route estimate supplied with this request
	TotalSeriesEpisodes   int                               // Deprecated: use EpisodeResolver instead
	EpisodeResolver       filter.EpisodeCountResolver       // Optional: resolver for accurate episode counts from metadata
	AbsoluteEpisodeNumber int                               // Optional: absolute episode number for anime (e.g., 1153 for One Piece)
	IsAnime               bool                              // True for anime content - requires waiting for Nyaa scraper
	IsDaily               bool                              // True for daily shows (talk shows, news) that use date-based naming
	TargetAirDate         string                            // For daily shows: air date in YYYY-MM-DD format
	EpisodeAirYear        int                               // Year the target episode aired (for year filter tolerance)
	EpisodeTitle          string                            // Name of the target episode: languages named in it are not the release's (quality presets)
	SeasonPremiereYear    int                               // Premiere year of the requested season only.
	EpisodeReleased       bool                              // True only when metadata confirms the target episode has aired
	IncludeFiltered       bool                              // When true, return filtered results alongside passed results
	IncludeScoreBreakdown bool                              // When true, attach per-criterion scoring details (admin search tester)
	SkipFilter            bool                              // When true, skip filtering entirely (used by SearchTest)
	UseDownloadRanking    bool                              // When true, apply download-only preferred terms as a final ranking boost
	SeasonPacksOnly       bool                              // When true, keep only releases that cover the whole target season ("Download Season")
	// QualityPreset requests a quality preset for this search ("simple" for
	// the simple ranking); honoured when settings allow request overrides.
	QualityPreset string
	// PresetTitleID is the title's canonical ID (canonicalPrequeueTitleID),
	// under which picked presets are remembered; TitleID when empty.
	PresetTitleID string
	// RuntimeMinutes is the title's runtime (per episode for series), used
	// by quality presets for size limits and preferred sizes.
	RuntimeMinutes int

	activePreset   *qualityprofiles.Active
	presetResolved bool
	// presetFallbackFilters keeps the search's own filters (the preset mode
	// strips the preferences) for a source whose preset chain falls back to
	// the simple ranking in the split search.
	presetFallbackFilters *presetFallbackFilters

	// seriesNameShared reports whether another series shares this one's name
	// (title_collision.go); nil when not checked.
	seriesNameShared func() bool

	// Internal Newznab request controls used by the daily-show tiered search.
	usenetSearchType      string
	usenetTitle           string
	usenetSeason          string
	usenetEpisode         string
	usenetUseID           bool
	disableSeasonFallback bool
	requiredSearchTitles  []string
	// usenetPreferMovieID marks the primary movie query so a stealth indexer with
	// movie id-search enabled queries it as t=movie&imdbid (alternate queries stay
	// free-text and act as the fallback). Set only on the primary (priority 0).
	usenetPreferMovieID bool
}

type searchCacheKeyPayload struct {
	ExplicitAudioLanguage string                           `json:"explicitAudioLanguage,omitempty"`
	AudioLanguage         string                           `json:"audioLanguage"`
	QueryTitles           []string                         `json:"queryTitles,omitempty"`
	EpisodeAliases        []mediaidentity.AnthologyEpisode `json:"episodeAliases,omitempty"`
	Mode                  string                           `json:"mode"`
	Options               searchCacheOptions               `json:"options"`
	AlternateTitles       []string                         `json:"alternateTitles,omitempty"`
	Settings              searchRelevantSettings           `json:"settings"`
	FilterSettings        models.FilterSettings
	FilterBundle          effectiveFilterBundle
	AnimeSettings         models.AnimeFilteringSettings
	FilterOverrides       effectiveOverrides
	RankingSettings       searchRankingSettings
	RankingCriteria       []config.RankingCriterion
	RankingBundle         effectiveRankingBundle
}

type searchRelevantSettings struct {
	Indexers        []config.IndexerConfig
	TorrentScrapers []config.TorrentScraperConfig
	Streaming       searchStreamingSettings
	Metadata        searchMetadataSettings
	Usenet          []config.UsenetSettings
	DebridProviders []config.DebridProviderSettings
}

type searchStreamingSettings struct {
	ServiceMode               config.StreamingServiceMode
	SearchMode                config.SearchMode
	IndexerTimeoutSec         float64
	MaxAlternateTitleSearches int
	MaxDailyUsenetQueries     int
}

type searchMetadataSettings struct {
	Language         []string
	PrimaryLanguage  string
	AllowAdultSearch bool
}

type searchRankingSettings struct {
	PreferredScraper string
	ServicePriority  config.StreamingServicePriority
}

type searchCacheOptions struct {
	Numbering             *models.EpisodeNumbering `json:"numbering,omitempty"`
	TitleID               string
	Query                 string
	Categories            []string
	MaxResults            int
	IMDBID                string
	TVDBID                int64
	MediaType             string
	Year                  int
	CountryCode           string
	UserID                string
	TotalSeriesEpisodes   int
	HasEpisodeResolver    bool
	AbsoluteEpisodeNumber int
	IsAnime               bool
	IsDaily               bool
	TargetAirDate         string
	EpisodeAirYear        int
	SeasonPremiereYear    int // Premiere year of the requested season only.
	EpisodeReleased       bool
	IncludeFiltered       bool
	SkipFilter            bool
	UseDownloadRanking    bool
	SeasonPacksOnly       bool
	// Preset size limits and episode-title languages depend on these; they
	// are only part of the key while a preset ranks, so a search without one
	// shares its cache entry across callers that pass different values.
	RuntimeMinutes int    `json:",omitempty"`
	EpisodeTitle   string `json:",omitempty"`
}

func buildSearchCacheOptions(opts SearchOptions) searchCacheOptions {
	out := searchCacheOptions{
		Numbering:             opts.Numbering,
		TitleID:               opts.TitleID,
		Query:                 opts.Query,
		Categories:            append([]string(nil), opts.Categories...),
		MaxResults:            opts.MaxResults,
		IMDBID:                opts.IMDBID,
		TVDBID:                opts.TVDBID,
		MediaType:             opts.MediaType,
		Year:                  opts.Year,
		CountryCode:           opts.CountryCode,
		UserID:                opts.UserID,
		TotalSeriesEpisodes:   opts.TotalSeriesEpisodes,
		HasEpisodeResolver:    opts.EpisodeResolver != nil,
		AbsoluteEpisodeNumber: opts.AbsoluteEpisodeNumber,
		IsAnime:               opts.IsAnime,
		IsDaily:               opts.IsDaily,
		TargetAirDate:         opts.TargetAirDate,
		EpisodeAirYear:        opts.EpisodeAirYear,
		SeasonPremiereYear:    opts.SeasonPremiereYear,
		EpisodeReleased:       opts.EpisodeReleased,
		IncludeFiltered:       opts.IncludeFiltered,
		SkipFilter:            opts.SkipFilter,
		UseDownloadRanking:    opts.UseDownloadRanking,
		SeasonPacksOnly:       opts.SeasonPacksOnly,
	}
	if opts.activePreset != nil {
		out.RuntimeMinutes = opts.RuntimeMinutes
		out.EpisodeTitle = opts.EpisodeTitle
	}
	return out
}

func buildSearchRelevantSettings(settings config.Settings) searchRelevantSettings {
	return searchRelevantSettings{
		Indexers:        append([]config.IndexerConfig(nil), settings.Indexers...),
		TorrentScrapers: append([]config.TorrentScraperConfig(nil), settings.TorrentScrapers...),
		Streaming: searchStreamingSettings{
			ServiceMode:               settings.Streaming.ServiceMode,
			SearchMode:                settings.Streaming.SearchMode,
			IndexerTimeoutSec:         settings.Streaming.IndexerTimeoutSec,
			MaxAlternateTitleSearches: settings.Streaming.MaxAlternateTitleSearches,
			MaxDailyUsenetQueries:     settings.Streaming.MaxDailyUsenetQueries,
		},
		Metadata: searchMetadataSettings{
			Language:         append([]string(nil), settings.Metadata.Language...),
			PrimaryLanguage:  settings.Metadata.PrimaryLanguage,
			AllowAdultSearch: settings.Metadata.AllowAdultSearch,
		},
		Usenet:          append([]config.UsenetSettings(nil), settings.Usenet...),
		DebridProviders: append([]config.DebridProviderSettings(nil), settings.Streaming.DebridProviders...),
	}
}

func buildSearchRankingSettings(settings config.Settings) searchRankingSettings {
	return searchRankingSettings{
		PreferredScraper: settings.Filtering.PreferredScraper,
		ServicePriority:  settings.Filtering.ServicePriority,
	}
}

func (s *Service) searchCacheKey(mode string, opts SearchOptions, settings config.Settings, alternateTitles []string, filterSettings models.FilterSettings, filterBundle effectiveFilterBundle, animeSettings models.AnimeFilteringSettings, filterOverrides effectiveOverrides, rankingCriteria []config.RankingCriterion, rankingBundle effectiveRankingBundle) string {
	parsedMappingQuery := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	payload := searchCacheKeyPayload{
		AudioLanguage:         s.getEffectiveAudioLanguage(opts.UserID, opts.ClientID, settings),
		ExplicitAudioLanguage: s.explicitAudioLanguageFor(opts),
		QueryTitles:           opts.requiredSearchTitles,
		EpisodeAliases:        mediaidentity.ReleaseEpisodeAliases(opts.TitleID, parsedMappingQuery.Season, parsedMappingQuery.Episode, opts.Numbering),
		Mode:                  mode,
		Options:               buildSearchCacheOptions(opts),
		AlternateTitles:       append([]string(nil), alternateTitles...),
		Settings:              buildSearchRelevantSettings(settings),
		FilterSettings:        filterSettings,
		FilterBundle:          filterBundle,
		AnimeSettings:         animeSettings,
		FilterOverrides:       filterOverrides,
		RankingSettings:       buildSearchRankingSettings(settings),
		RankingCriteria:       append([]config.RankingCriterion(nil), rankingCriteria...),
		RankingBundle:         rankingBundle,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// splitRawCacheKey keys SearchSplit's raw cache. Outside the daily tiers the
// split path fetches without filters and filters/ranks after the cache, so the
// key leaves out filter and ranking settings: clients of one user with different
// filter overrides (several TVs pre-warming the same title) then share one
// indexer search instead of each hitting every indexer. Daily searches use the
// filters to pick a tier, so they keep the full key. searchRawResults filters
// usenet results before caching and keeps the full "raw" key; the different
// mode keeps the two from ever sharing an entry.
func (s *Service) splitRawCacheKey(opts SearchOptions, settings config.Settings, cacheTitles []string, filterSettings models.FilterSettings, filterBundle effectiveFilterBundle, animeSettings models.AnimeFilteringSettings, filterOverrides effectiveOverrides, rankingCriteria []config.RankingCriterion, rankingBundle effectiveRankingBundle) string {
	if opts.IsDaily && strings.TrimSpace(opts.TargetAirDate) != "" {
		return s.searchCacheKey("raw", opts, settings, cacheTitles, filterSettings, filterBundle, animeSettings, filterOverrides, rankingCriteria, rankingBundle)
	}
	return s.searchCacheKey("raw-unfiltered", opts, settings, cacheTitles, models.FilterSettings{}, effectiveFilterBundle{}, models.AnimeFilteringSettings{}, effectiveOverrides{}, nil, effectiveRankingBundle{})
}

func (s *Service) getCachedSearchResults(key string, now time.Time) ([]models.NZBResult, bool) {
	if s == nil || key == "" {
		return nil, false
	}
	s.searchCacheMu.RLock()
	entry, ok := s.searchCache[key]
	s.searchCacheMu.RUnlock()
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		s.searchCacheMu.Lock()
		if current, ok := s.searchCache[key]; ok && !now.Before(current.expiresAt) {
			delete(s.searchCache, key)
		}
		s.searchCacheMu.Unlock()
		return nil, false
	}
	return cloneNZBResults(entry.results), true
}

func (s *Service) setCachedSearchResults(key string, results []models.NZBResult, now time.Time) {
	s.setCachedSearchResultsFor(key, results, now, searchResultsCacheTTL)
}

// partialSearchCacheTTL holds results from a search where some provider failed
// or came back incomplete. Long enough that clients warming the same title
// together share one indexer search, short enough that the failed provider is
// asked again soon.
const partialSearchCacheTTL = 2 * time.Minute

// cacheSearchOutcome caches a complete search for the normal TTL and a partial
// one (some results despite a failure) briefly.
func (s *Service) cacheSearchOutcome(key, query string, results []models.NZBResult, complete bool) {
	now := time.Now()
	if complete {
		s.setCachedSearchResults(key, results, now)
		return
	}
	if len(results) > 0 {
		log.Printf("[indexer] caching partial results for query=%q for %s because one or more providers failed", query, partialSearchCacheTTL)
		s.setCachedSearchResultsFor(key, results, now, partialSearchCacheTTL)
		return
	}
	log.Printf("[indexer] skipping raw search cache for query=%q because one or more providers failed", query)
}

func (s *Service) setCachedSearchResultsFor(key string, results []models.NZBResult, now time.Time, ttl time.Duration) {
	if s == nil || key == "" {
		return
	}
	s.searchCacheMu.Lock()
	defer s.searchCacheMu.Unlock()
	if s.searchCache == nil {
		s.searchCache = make(map[string]searchCacheEntry)
	}
	s.pruneExpiredSearchCacheLocked(now)
	if len(s.searchCache) >= searchResultsCacheMaxEntries {
		s.pruneOldestSearchCacheEntryLocked()
	}
	s.searchCache[key] = searchCacheEntry{
		results:   cloneNZBResults(results),
		expiresAt: now.Add(ttl),
	}
}

func (s *Service) pruneExpiredSearchCacheLocked(now time.Time) {
	for key, entry := range s.searchCache {
		if !now.Before(entry.expiresAt) {
			delete(s.searchCache, key)
		}
	}
}

func (s *Service) pruneOldestSearchCacheEntryLocked() {
	var oldestKey string
	var oldestExpiresAt time.Time
	for key, entry := range s.searchCache {
		if oldestKey == "" || entry.expiresAt.Before(oldestExpiresAt) {
			oldestKey = key
			oldestExpiresAt = entry.expiresAt
		}
	}
	if oldestKey != "" {
		delete(s.searchCache, oldestKey)
	}
}

func cloneNZBResults(results []models.NZBResult) []models.NZBResult {
	if len(results) == 0 {
		return nil
	}
	out := make([]models.NZBResult, len(results))
	copy(out, results)
	for i := range out {
		if results[i].Categories != nil {
			out[i].Categories = append([]string(nil), results[i].Categories...)
		}
		if results[i].Attributes != nil {
			out[i].Attributes = make(map[string]string, len(results[i].Attributes))
			for k, v := range results[i].Attributes {
				out[i].Attributes[k] = v
			}
		}
	}
	return out
}

// annotateDailySearchResults carries request-specific daily-show identity into
// playback resolution. This must be applied consistently to standard, combined
// IncludeFiltered, and split searches because cached torrent contents may use a
// broadcast date instead of S##E## naming.
func annotateDailySearchResults(results []models.NZBResult, opts SearchOptions) bool {
	if !opts.IsDaily && strings.TrimSpace(opts.TargetAirDate) == "" {
		return false
	}
	for i := range results {
		if results[i].Attributes == nil {
			results[i].Attributes = make(map[string]string)
		}
		if opts.IsDaily {
			results[i].Attributes["isDaily"] = "true"
		}
		if opts.TargetAirDate != "" {
			results[i].Attributes["targetAirDate"] = opts.TargetAirDate
		}
	}
	return true
}

// SetDemoCatalog makes every search return only the demo catalog's files.
func (s *Service) SetDemoCatalog(catalog *demomedia.Catalog) {
	s.demo = catalog
}

func (s *Service) demoScored(opts SearchOptions) []models.ScoredNZBResult {
	results := s.demo.Results(opts.IMDBID, opts.Query, opts.MediaType)
	scored := make([]models.ScoredNZBResult, len(results))
	for i, r := range results {
		scored[i] = models.ScoredNZBResult{NZBResult: r, FilterStatus: "passed"}
	}
	return scored
}
