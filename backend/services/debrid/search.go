package debrid

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/utils/filter"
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

// userSettingsProvider retrieves per-user settings.
type userSettingsProvider interface {
	Get(userID string) (*models.UserSettings, error)
}

// clientSettingsProvider retrieves per-(device, person) filter settings.
type clientSettingsProvider interface {
	Get(clientID, userID string) (*models.ClientFilterSettings, error)
}

// imdbResolver resolves IMDB IDs from title metadata when not available from primary sources.
type imdbResolver interface {
	ResolveIMDBID(ctx context.Context, title string, mediaType string, year int) string
}

// SearchOptions mirrors the indexer search contract but is scoped for debrid providers.
type SearchOptions struct {
	Numbering *models.EpisodeNumbering `json:"numbering,omitempty"`
	TitleID   string
	Query     string
	// FilterQuery names the requested title and episode when Query is only a
	// search variant (an alternate title, or an anime absolute "Title 12").
	// Filtering and result targets use it; scrapers still search Query.
	FilterQuery           string
	Categories            []string
	MaxResults            int
	IMDBID                string                      // Optional IMDB ID to bypass metadata search
	MediaType             string                      // Optional: "movie" or "series" - helps with filtering
	Year                  int                         // Optional: Release year - helps with filtering
	AlternateTitles       []string                    // Optional: alternate or foreign titles for fuzzy filtering
	UserID                string                      // Optional: user ID for per-user filtering settings
	ClientID              string                      // Optional: client ID for per-client filtering settings
	TotalSeriesEpisodes   int                         // Deprecated: use EpisodeResolver instead
	EpisodeResolver       filter.EpisodeCountResolver // Optional: resolver for accurate episode counts from metadata
	AbsoluteEpisodeNumber int                         // Optional: absolute episode number for anime (e.g., 1153 for One Piece)
	IsAnime               bool                        // True for anime content - requires waiting for Nyaa scraper
	IsDaily               bool                        // True for daily shows (talk shows, news) - enables date-based matching
	TargetAirDate         string                      // For daily shows: air date in YYYY-MM-DD format
	EpisodeAirYear        int                         // Year the target episode aired (for year filter tolerance)
	SeasonPremiereYear    int                         // Premiere year of the requested season only.
	EpisodeReleased       bool                        // True only when metadata confirms the target episode has aired
	SkipFilter            bool                        // When true, skip result filtering (used by SearchTest)
	SeasonPacksOnly       bool                        // When true, keep only releases that cover the whole target season
	// PreferenceFiltersOff drops preference filters (sizes, resolution, HDR,
	// terms) because an active quality preset decides what is wanted.
	// Adaptive device caps still apply.
	PreferenceFiltersOff bool
	// SkipIMDBScrapers skips scrapers that look up by IMDB ID and ignore the
	// query text (AIOStreams, Torrentio, direct Stremio). Alternate-title
	// searches set it so those scrapers run once, not once per title.
	SkipIMDBScrapers bool
}

// SearchService coordinates queries against configured debrid providers.
type SearchService struct {
	cfg            *config.Manager
	scrapers       []Scraper
	customScrapers bool
	userSettings   userSettingsProvider
	clientSettings clientSettingsProvider
	imdbResolver   imdbResolver
}

// NewSearchService constructs a new debrid search service.
// If no scrapers are provided, it builds them from config settings.
func NewSearchService(cfg *config.Manager, scrapers ...Scraper) *SearchService {
	customScrapers := len(scrapers) > 0
	if len(scrapers) == 0 {
		scrapers = buildScrapersFromConfig(cfg)
	}
	if len(scrapers) == 0 {
		// Fallback to torrentio if no scrapers configured
		scrapers = []Scraper{NewTorrentioScraper(nil, "", "", "")}
	}
	return &SearchService{
		cfg:            cfg,
		scrapers:       scrapers,
		customScrapers: customScrapers,
	}
}

// buildScrapersFromConfig creates scrapers based on torrentScrapers config.
func buildScrapersFromConfig(cfg *config.Manager) []Scraper {
	if cfg == nil {
		return nil
	}
	settings, err := cfg.Load()
	if err != nil {
		log.Printf("[debrid] failed to load config for scrapers: %v", err)
		return nil
	}
	return buildScrapersFromSettings(settings)
}

func buildScrapersFromSettings(settings config.Settings) []Scraper {
	// Create HTTP client with configured timeout (default 5s)
	timeout := settings.Streaming.IndexerTimeoutSec
	if timeout <= 0 {
		timeout = 5 // Default to 5 seconds
	}
	httpClient := &http.Client{Timeout: time.Duration(timeout * float64(time.Second))}
	log.Printf("[debrid] Using indexer timeout: %.1fs", timeout)

	var scrapers []Scraper
	for _, scraperCfg := range settings.TorrentScrapers {
		if !scraperCfg.Enabled {
			continue
		}
		previousCount := len(scrapers)
		switch strings.ToLower(scraperCfg.Type) {
		case "torrentio":
			log.Printf("[debrid] Initializing Torrentio scraper: %s (custom URL=%v)", scraperCfg.Name, strings.TrimSpace(scraperCfg.URL) != "")
			scrapers = append(scrapers, NewTorrentioScraper(httpClient, scraperCfg.Options, scraperCfg.Name, scraperCfg.URL))
		case "jackett":
			if scraperCfg.URL == "" || scraperCfg.APIKey == "" {
				log.Printf("[debrid] Skipping Jackett scraper %s: missing URL or API key", scraperCfg.Name)
				continue
			}
			log.Printf("[debrid] Initializing Jackett scraper: %s at %s", scraperCfg.Name, requestsecurity.URLForLog(scraperCfg.URL))
			scrapers = append(scrapers, NewJackettScraper(scraperCfg.URL, scraperCfg.APIKey, scraperCfg.Name, httpClient))
		case "prowlarr":
			if scraperCfg.URL == "" || scraperCfg.APIKey == "" {
				log.Printf("[debrid] Skipping Prowlarr scraper %s: missing Torznab URL or API key", scraperCfg.Name)
				continue
			}
			log.Printf("[debrid] Initializing Prowlarr scraper: %s at %s", scraperCfg.Name, requestsecurity.URLForLog(scraperCfg.URL))
			scrapers = append(scrapers, NewProwlarrScraper(scraperCfg.URL, scraperCfg.APIKey, scraperCfg.Name, httpClient))
		case "zilean":
			if scraperCfg.URL == "" {
				log.Printf("[debrid] Skipping Zilean scraper %s: missing URL", scraperCfg.Name)
				continue
			}
			log.Printf("[debrid] Initializing Zilean scraper: %s at %s", scraperCfg.Name, requestsecurity.URLForLog(scraperCfg.URL))
			scrapers = append(scrapers, NewZileanScraper(scraperCfg.URL, scraperCfg.Name, httpClient))
		case "aiostreams":
			if scraperCfg.URL == "" {
				log.Printf("[debrid] Skipping AIOStreams scraper %s: missing URL", scraperCfg.Name)
				continue
			}
			passthroughFormat := scraperCfg.Config["passthroughFormat"] == "true"
			log.Printf("[debrid] Initializing AIOStreams scraper: %s at %s (passthrough=%v)", scraperCfg.Name, requestsecurity.URLForLog(scraperCfg.URL), passthroughFormat)
			scrapers = append(scrapers, NewAIOStreamsScraper(scraperCfg.URL, scraperCfg.Name, passthroughFormat, httpClient))
		case directStremioType:
			if scraperCfg.URL == "" {
				log.Printf("[debrid] Skipping direct Stremio scraper %s: missing URL", scraperCfg.Name)
				continue
			}
			log.Printf("[debrid] Initializing direct Stremio scraper: %s at %s", scraperCfg.Name, requestsecurity.URLForLog(scraperCfg.URL))
			scrapers = append(scrapers, NewDirectStremioScraper(scraperCfg.URL, scraperCfg.Name, httpClient))
		case "nyaa":
			baseURL := scraperCfg.URL
			if baseURL == "" {
				baseURL = "https://nyaa.si" // Default URL
			}
			category := scraperCfg.Config["category"]
			if category == "" {
				category = "1_2" // Default: Anime - English-translated
			}
			filter := scraperCfg.Config["filter"]
			if filter == "" {
				filter = "0" // Default: No filter
			}
			log.Printf("[debrid] Initializing Nyaa scraper: %s at %s (category: %s, filter: %s)", scraperCfg.Name, requestsecurity.URLForLog(baseURL), category, filter)
			scrapers = append(scrapers, NewNyaaScraper(baseURL, scraperCfg.Name, category, filter, httpClient))
		case "comet":
			baseURL := scraperCfg.URL
			if baseURL == "" {
				baseURL = cometDefaultBaseURL
			}
			log.Printf("[debrid] Initializing Comet scraper: %s at %s", scraperCfg.Name, requestsecurity.URLForLog(baseURL))
			scrapers = append(scrapers, NewCometScraper(httpClient, baseURL, scraperCfg.Options, scraperCfg.Name))
		case "mediafusion":
			baseURL := scraperCfg.URL
			if baseURL == "" {
				baseURL = mediafusionDefaultBaseURL
			}
			log.Printf("[debrid] Initializing MediaFusion scraper: %s at %s", scraperCfg.Name, requestsecurity.URLForLog(baseURL))
			scrapers = append(scrapers, NewMediaFusionScraper(httpClient, baseURL, scraperCfg.Name))
		case "internetarchive":
			log.Printf("[debrid] Initializing Internet Archive scraper: %s", scraperCfg.Name)
			scrapers = append(scrapers, NewInternetArchiveScraper(httpClient, scraperCfg.URL, scraperCfg.Name, scraperCfg.Config))
		default:
			log.Printf("[debrid] Unknown scraper type: %s", scraperCfg.Type)
		}
		if scraperCfg.SkipNameFiltering && len(scrapers) > previousCount {
			scrapers[len(scrapers)-1] = &nameFilteringScraper{Scraper: scrapers[len(scrapers)-1]}
		}
	}
	return scrapers
}

// SetUserSettingsProvider sets the user settings provider for per-user filtering.
func (s *SearchService) SetUserSettingsProvider(provider userSettingsProvider) {
	s.userSettings = provider
}

// SetClientSettingsProvider sets the client settings provider for per-client filtering.
func (s *SearchService) SetClientSettingsProvider(provider clientSettingsProvider) {
	s.clientSettings = provider
}

// SetIMDBResolver sets the IMDB resolver for fallback ID resolution.
func (s *SearchService) SetIMDBResolver(resolver imdbResolver) {
	s.imdbResolver = resolver
}

func ApplyUserFilterOverrides(dst *models.FilterSettings, src models.FilterSettings) {
	if src.MaxSizeMovieGB != nil {
		dst.MaxSizeMovieGB = src.MaxSizeMovieGB
	}
	if src.MaxSizeEpisodeGB != nil {
		dst.MaxSizeEpisodeGB = src.MaxSizeEpisodeGB
	}
	if src.MaxResolution != nil {
		dst.MaxResolution = src.MaxResolution
	}
	if src.HDRDVPolicy != "" {
		dst.HDRDVPolicy = src.HDRDVPolicy
	}
	if src.RequiredTerms != nil {
		dst.RequiredTerms = src.RequiredTerms
	}
	if src.FilterOutTerms != nil {
		dst.FilterOutTerms = src.FilterOutTerms
	}
	if src.PreferredTerms != nil {
		dst.PreferredTerms = src.PreferredTerms
	}
	if src.NonPreferredTerms != nil {
		dst.NonPreferredTerms = src.NonPreferredTerms
	}
	if src.DownloadPreferredTerms != nil {
		dst.DownloadPreferredTerms = src.DownloadPreferredTerms
	}
	if src.PreferredScraper != nil {
		dst.PreferredScraper = src.PreferredScraper
	}
	if src.ServicePriority != nil {
		dst.ServicePriority = src.ServicePriority
	}
	if src.UnknownTrackPolicy != "" {
		dst.UnknownTrackPolicy = src.UnknownTrackPolicy
	}
	if src.AdaptivePlaybackEnabled != nil {
		dst.AdaptivePlaybackEnabled = src.AdaptivePlaybackEnabled
	}
	if src.AdaptiveTargetBufferFactor != nil {
		dst.AdaptiveTargetBufferFactor = src.AdaptiveTargetBufferFactor
	}
	if src.RealDebridRestrictedTermsFilterEnabled != nil {
		dst.RealDebridRestrictedTermsFilterEnabled = src.RealDebridRestrictedTermsFilterEnabled
	}
}

func ApplyClientFilterOverrides(dst *models.FilterSettings, src *models.ClientFilterSettings) {
	if src == nil {
		return
	}
	if src.MaxSizeMovieGB != nil {
		dst.MaxSizeMovieGB = src.MaxSizeMovieGB
	}
	if src.MaxSizeEpisodeGB != nil {
		dst.MaxSizeEpisodeGB = src.MaxSizeEpisodeGB
	}
	if src.MaxResolution != nil {
		dst.MaxResolution = models.StringPtr(*src.MaxResolution)
	}
	if src.HDRDVPolicy != nil {
		dst.HDRDVPolicy = *src.HDRDVPolicy
	}
	if src.RequiredTerms != nil {
		dst.RequiredTerms = *src.RequiredTerms
	}
	if src.FilterOutTerms != nil {
		dst.FilterOutTerms = *src.FilterOutTerms
	}
	if src.PreferredTerms != nil {
		dst.PreferredTerms = *src.PreferredTerms
	}
	if src.NonPreferredTerms != nil {
		dst.NonPreferredTerms = *src.NonPreferredTerms
	}
	if src.DownloadPreferredTerms != nil {
		dst.DownloadPreferredTerms = *src.DownloadPreferredTerms
	}
	if src.UnknownTrackPolicy != nil {
		dst.UnknownTrackPolicy = *src.UnknownTrackPolicy
	}
	if src.RealDebridRestrictedTermsFilterEnabled != nil {
		dst.RealDebridRestrictedTermsFilterEnabled = src.RealDebridRestrictedTermsFilterEnabled
	}
}

// ReloadScrapers rebuilds the scraper list from current config.
// This allows hot reloading when torrent scraper settings change.
func (s *SearchService) ReloadScrapers() {
	scrapers := buildScrapersFromConfig(s.cfg)
	if len(scrapers) == 0 {
		// Fallback to torrentio if no scrapers configured
		scrapers = []Scraper{NewTorrentioScraper(nil, "", "", "")}
	}
	s.scrapers = scrapers
	log.Printf("[debrid] reloaded %d scraper(s)", len(scrapers))
}

// IsOnlyAIOStreamsEnabled returns true if AIOStreams is the only enabled scraper in the config.
func IsOnlyAIOStreamsEnabled(scrapers []config.TorrentScraperConfig) bool {
	aioEnabled := false
	otherEnabled := false

	for _, s := range scrapers {
		if !s.Enabled {
			continue
		}
		if strings.ToLower(strings.TrimSpace(s.Type)) == "aiostreams" {
			aioEnabled = true
		} else {
			otherEnabled = true
		}
	}

	return aioEnabled && !otherEnabled
}
