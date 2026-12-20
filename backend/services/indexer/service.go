package indexer

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/config"
	"novastream/internal/dnscache"
	"novastream/internal/providerbreaker"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/demomedia"
)

// newznabQuerySanitizer removes special characters that interfere with newznab/torznab search APIs.
// Characters like !, ?, :, &, etc. are often interpreted as search operators or cause empty results.
// Periods are included because release names use them as word separators, so a title like
// "Once Upon a Time... in Hollywood" otherwise sends literal dots that break matching.
// Apostrophes/single quotes are handled separately (stripped without adding spaces) to keep
// contractions intact (e.g. "Don't" → "Dont" not "Don t").
var newznabQuerySanitizer = regexp.MustCompile(`[!?:&,/;"()[\]{}.]+`)

// xmlEntityPattern matches valid XML entity references: &name; &#NNN; &#xHHH;
var xmlEntityPattern = regexp.MustCompile(`^([a-zA-Z]+;|#[0-9]+;|#x[0-9a-fA-F]+;)`)

var (
	resolution2160Pattern = regexp.MustCompile(`(?i)(^|[^a-z0-9])(?:2160[pi]?|4k|uhd)([^a-z0-9]|$)`)
	resolution1080Pattern = regexp.MustCompile(`(?i)(^|[^a-z0-9])1080[pi]?([^a-z0-9]|$)`)
	resolution720Pattern  = regexp.MustCompile(`(?i)(^|[^a-z0-9])720[pi]?([^a-z0-9]|$)`)
	resolution576Pattern  = regexp.MustCompile(`(?i)(^|[^a-z0-9])576[pi]?([^a-z0-9]|$)`)
	resolution480Pattern  = regexp.MustCompile(`(?i)(^|[^a-z0-9])480[pi]?([^a-z0-9]|$)`)
	releaseDedupTokenSep  = regexp.MustCompile(`[^a-z0-9]+`)
)

var sportsEventSideContentFilterTerms = []string{
	`/\bearly[\s._-]*prelims?\b/`,
	`/\bprelims?\b/`,
	`/\bembedded\b/`,
	`/\bvlog\b/`,
	`/\bweigh[\s._-]*ins?\b/`,
	`/\bpress[\s._-]*conference\b/`,
	`/\bpost[\s._-]*fight\b/`,
	`/\bcountdown\b/`,
}

const (
	searchResultsCacheTTL        = 15 * time.Minute
	searchResultsCacheMaxEntries = 256
)

// sanitizeXMLAmpersands escapes unescaped ampersands in XML that aren't part of valid entity references.
// This fixes malformed XML from indexers that don't properly escape titles like "Tom & Jerry".
func sanitizeXMLAmpersands(data []byte) ([]byte, int) {
	var result []byte
	fixCount := 0
	i := 0
	for i < len(data) {
		if data[i] == '&' {
			// Check if this is a valid entity reference
			remaining := data[i+1:]
			if xmlEntityPattern.Match(remaining) {
				// Valid entity, keep as-is
				result = append(result, '&')
			} else {
				// Bare ampersand, escape it
				result = append(result, []byte("&amp;")...)
				fixCount++
			}
		} else {
			result = append(result, data[i])
		}
		i++
	}
	return result, fixCount
}

// sanitizeNewznabQuery cleans up a search query for newznab/torznab APIs.
func sanitizeNewznabQuery(query string) string {
	cleaned := normalizeToASCII(query)
	// Strip apostrophes/single quotes without adding spaces (keeps contractions like "Don't" → "Dont")
	cleaned = strings.ReplaceAll(cleaned, "'", "")
	cleaned = strings.ReplaceAll(cleaned, "\u2019", "") // right single quotation mark (curly apostrophe)
	cleaned = strings.ReplaceAll(cleaned, "\u2018", "") // left single quotation mark
	// Remove other problematic special characters (replace with space)
	cleaned = newznabQuerySanitizer.ReplaceAllString(cleaned, " ")
	// Collapse multiple spaces into one and trim
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	return cleaned
}

// newznabIMDBID normalises an IMDb id to the digits Newznab expects for the
// imdbid parameter — no leading "tt", e.g. "tt0133093" -> "0133093". Returns ""
// when the input is empty or not a plain IMDb id, so the caller can fall back to
// a free-text search.
func newznabIMDBID(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && strings.EqualFold(s[:2], "tt") {
		s = s[2:]
	}
	if s == "" {
		return ""
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return s
}

// defaultNewznabCategory returns the standard Newznab parent category for a
// media type (as Radarr/Sonarr scope their searches), or "" when unknown.
func defaultNewznabCategory(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie", "movies", "film":
		return "2000"
	case "series", "tv", "show", "episode":
		return "5000"
	default:
		return ""
	}
}

// userSettingsProvider retrieves per-user settings.
type userSettingsProvider interface {
	Get(userID string) (*models.UserSettings, error)
}

// clientSettingsProvider retrieves per-(device, person) filter settings.
type clientSettingsProvider interface {
	Get(clientID, userID string) (*models.ClientFilterSettings, error)
}

type (
	debridSearchService interface {
		Search(context.Context, debrid.SearchOptions) ([]models.NZBResult, error)
	}

	debridPlaybackService interface {
		FilterCachedResults(context.Context, []models.NZBResult) []models.NZBResult
	}

	metadataSearchService interface {
		Search(context.Context, string, string) ([]models.SearchResult, error)
	}

	// metadataLocalizedTitleResolver resolves the same catalog item in a
	// requested language. It is optional so lightweight test doubles and custom
	// metadata implementations only need to provide Search.
	metadataLocalizedTitleResolver interface {
		ResolveSearchTitle(context.Context, string, string, int, string, string) (*models.Title, error)
	}

	// metadataAliasService is optionally implemented by the metadata service
	// to provide full TVDB aliases (international titles) for a given title.
	metadataAliasService interface {
		FetchAliases(mediaType string, tvdbID int64) []string
		FetchAliasesWithLanguage(mediaType string, tvdbID int64) []models.LanguageAlias
	}

	metadataTitleAliasService interface {
		FetchAliasesForTitle(context.Context, string, int64, int64) []models.LanguageAlias
	}
)

type Service struct {
	demo           *demomedia.Catalog // demo mode: the only source of results
	cfg            *config.Manager
	httpc          *http.Client
	debrid         debridSearchService
	debridPlayback debridPlaybackService
	metadata       metadataSearchService
	userSettings   userSettingsProvider
	clientSettings clientSettingsProvider

	searchCacheMu sync.RWMutex
	searchCache   map[string]searchCacheEntry
	// indexerCalls shares identical indexer API calls (see search_dedup.go).
	indexerCalls indexerCallDedup

	dailyUsenetMu          sync.RWMutex
	dailyUsenetPreferences map[string]dailyUsenetPreference

	// stealthCaps throttles the per-indexer t=caps handshake and keeps the
	// category families it reported (see stealth_caps.go). Lazily initialised
	// under stealthCapsMu.
	stealthCapsMu sync.Mutex
	stealthCaps   map[string]*stealthCapsState

	// Usenet search call counters for diagnostics (atomic, safe for concurrent use).
	// Grep logs for [search-stats] to see totals during playback.
	searchCount        atomic.Int64 // top-level Search calls (manual search)
	searchSplitCount   atomic.Int64 // top-level SearchWithScoringSplit calls (prequeue streaming search)
	usenetAPICallCount atomic.Int64 // individual usenet/torznab indexer API calls
	providerBreaker    *providerbreaker.Breaker
	presets            QualityPresetProvider
	titlePresets       TitlePresetProvider

	// titleCollisions remembers which series share their name with another
	// series of another year (title_collision.go).
	titleCollisions titleCollisionCache
}

type searchCacheEntry struct {
	results   []models.NZBResult
	expiresAt time.Time
}

type dailyUsenetPreference struct {
	candidateKey string
	updatedAt    time.Time
}

func NewService(cfg *config.Manager, metadataSvc metadataSearchService, debridSvc debridSearchService) *Service {
	if debridSvc == nil {
		debridSvc = debrid.NewSearchService(cfg)
	}
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
	dnscache.ConfigureTransport(transport, dnscache.DefaultTTL)

	return &Service{
		cfg: cfg,
		httpc: &http.Client{
			Timeout:   20 * time.Second,
			Transport: transport,
		},
		debrid:                 debridSvc,
		debridPlayback:         debrid.NewPlaybackService(cfg, nil),
		metadata:               metadataSvc,
		searchCache:            make(map[string]searchCacheEntry),
		dailyUsenetPreferences: make(map[string]dailyUsenetPreference),
		providerBreaker:        providerbreaker.Shared(),
	}
}

// ClearSearchCache drops cached Search results. It is called when ranking or
// filtering settings change, and can also be used by tests/admin tools.
func (s *Service) ClearSearchCache() {
	if s == nil {
		return
	}
	s.searchCacheMu.Lock()
	defer s.searchCacheMu.Unlock()
	s.searchCache = make(map[string]searchCacheEntry)
}

// SetUserSettingsProvider sets the user settings provider for per-user filtering.
func (s *Service) SetUserSettingsProvider(provider userSettingsProvider) {
	s.userSettings = provider
}

// SetClientSettingsProvider sets the client settings provider for per-client filtering.
func (s *Service) SetClientSettingsProvider(provider clientSettingsProvider) {
	s.clientSettings = provider
}

// effectiveOverrides holds settings that were relocated from FilterSettings but
// still cascade through the global -> profile -> client override chain.
type effectiveOverrides struct {
	BypassFilteringForAIOStreamsOnly *bool
	MaxResultsPerResolution          *int
}

type effectiveFilterBundle struct {
	Default models.FilterSettings
	Debrid  models.FilterSettings
	Usenet  models.FilterSettings
	// caps are the adaptive device caps, kept so preset mode can reapply
	// them after dropping preference filters.
	caps models.AdaptiveCaps
}

type effectiveRankingBundle struct {
	Default            []config.RankingCriterion
	Debrid             []config.RankingCriterion
	Usenet             []config.RankingCriterion
	NewestReleaseFirst bool
}

func filterSettingsFromConfig(in config.FilterSettings) models.FilterSettings {
	return models.FilterSettings{
		MaxSizeMovieGB:                         models.FloatPtr(in.MaxSizeMovieGB),
		MaxSizeEpisodeGB:                       models.FloatPtr(in.MaxSizeEpisodeGB),
		MaxResolution:                          models.StringPtr(in.MaxResolution),
		HDRDVPolicy:                            models.HDRDVPolicy(in.HDRDVPolicy),
		RequiredTerms:                          append([]string(nil), in.RequiredTerms...),
		FilterOutTerms:                         append([]string(nil), in.FilterOutTerms...),
		PreferredTerms:                         append([]string(nil), in.PreferredTerms...),
		NonPreferredTerms:                      append([]string(nil), in.NonPreferredTerms...),
		DownloadPreferredTerms:                 append([]string(nil), in.DownloadPreferredTerms...),
		PreferredScraper:                       models.StringPtr(in.PreferredScraper),
		ServicePriority:                        models.StringPtr(string(in.ServicePriority)),
		UnknownTrackPolicy:                     string(in.UnknownTrackPolicy),
		AdaptivePlaybackEnabled:                models.BoolPtr(in.AdaptivePlaybackEnabled),
		AdaptiveTargetBufferFactor:             models.FloatPtr(in.AdaptiveTargetBufferFactor),
		RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(in.RealDebridRestrictedTermsFilterEnabled),
	}
}

func filterBundleForService(bundle effectiveFilterBundle, serviceType models.ContentServiceType) models.FilterSettings {
	switch serviceType {
	case models.ServiceTypeDebrid:
		return bundle.Debrid
	case models.ServiceTypeUsenet:
		return bundle.Usenet
	default:
		return bundle.Default
	}
}
