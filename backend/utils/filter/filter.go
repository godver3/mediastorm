package filter

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/language"

	"novastream/models"
)

var polishAudioReleasePattern = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:pldub|dubbing[ ._-]+pl|lektor[ ._-]+pl)(?:$|[^a-z0-9])`)

const (
	// SkipNameFilteringAttribute carries the configured debrid source preference.
	SkipNameFilteringAttribute = "skipNameFiltering"

	// MinTitleSimilarity is the minimum similarity score (0.0-1.0) required
	// for a result's title to match the expected title (90%)
	MinTitleSimilarity = 0.90

	// MaxYearDifference is the maximum difference in years allowed for movies
	MaxYearDifference = 1
)

var (
	resolution4320Pattern   = regexp.MustCompile(`(?i)(^|[^a-z0-9])(?:4320[pi]?|8k)([^a-z0-9]|$)`)
	resolution1440Pattern   = regexp.MustCompile(`(?i)(^|[^a-z0-9])1440[pi]?([^a-z0-9]|$)`)
	resolution2160Pattern   = regexp.MustCompile(`(?i)(^|[^a-z0-9])(?:2160[pi]?|4k|uhd)([^a-z0-9]|$)`)
	resolution1080Pattern   = regexp.MustCompile(`(?i)(^|[^a-z0-9])1080[pi]?([^a-z0-9]|$)`)
	resolution720Pattern    = regexp.MustCompile(`(?i)(^|[^a-z0-9])720[pi]?([^a-z0-9]|$)`)
	resolution576Pattern    = regexp.MustCompile(`(?i)(^|[^a-z0-9])576[pi]?([^a-z0-9]|$)`)
	resolution480Pattern    = regexp.MustCompile(`(?i)(^|[^a-z0-9])480[pi]?([^a-z0-9]|$)`)
	yearTokenPattern        = regexp.MustCompile(`^(?:19|20)\d{2}$`)
	yearWordPattern         = regexp.MustCompile(`\b(?:19|20)\d{2}\b`)
	formulaOneRoundPattern  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:f1|formula[.\s_-]*1)[^a-z0-9]+((?:19|20)\d{2})(?:x\d+)*(?:[^a-z0-9]+|x)(?:r|round)[.\s_-]*(\d{1,2})(?:[^a-z0-9]|$)`)
	formulaOneXPattern      = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:f1|formula[.\s_-]*1)[^a-z0-9]+((?:19|20)\d{2})x(\d{1,3})(?:[^a-z0-9]|$)`)
	yearRangePattern        = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])((?:19|20)\d{2})\s*[-–]\s*((?:19|20)\d{2})(?:[^a-z0-9]|$)`)
	episodeCodeTokenPattern = regexp.MustCompile(`(?i)^(?:s\d{1,4}e\d{1,5}|\d{1,4}x\d{1,5})$`)
	explicitEpisodePattern  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s\d{1,4}e\d{1,5}|\d{1,4}x\d{1,5})(?:[^a-z0-9]|$)`)
	seasonOnlyTokenPattern  = regexp.MustCompile(`(?i)^s\d{1,4}$`)
	absoluteSuffixPattern   = regexp.MustCompile(`^\d{1,5}$`)
	releaseBoundaryTokens   = map[string]struct{}{
		"480p":   {},
		"576p":   {},
		"720p":   {},
		"1080p":  {},
		"1080i":  {},
		"2160p":  {},
		"4k":     {},
		"uhd":    {},
		"web":    {},
		"webrip": {},
		"webdl":  {},
		"hdtv":   {},
		"bluray": {},
		"bdrip":  {},
		"brrip":  {},
		"dvdrip": {},
	}
	// Some Torznab indexers flatten bracketed anime release names such as
	// "[SubsPlease] One Piece - 1172" into "SubsPlease-One Piece-1172".
	// ptt-go then includes the release group in ParsedTitle, so retain a title
	// variant without the known prefix for identity matching.
	flattenedAnimeReleaseGroupPrefixes = []string{"subsplease"}
	// releaseLanguageTags end the title when some groups put them between
	// the title and the year ("Title.GERMAN.2007.DVDRip"). They are ordinary
	// words too ("The French Dispatch"), so only directly before a year, a
	// release boundary or a dual-language tag.
	releaseLanguageTags = map[string]struct{}{
		"german": {}, "deutsch": {}, "multi": {}, "french": {}, "truefrench": {}, "nordic": {},
	}
)

// HDRDVPolicy determines what HDR/DV content to exclude from search results.
type HDRDVPolicy string

const (
	// HDRDVPolicyNoExclusion excludes all HDR/DV content - only SDR allowed
	HDRDVPolicyNoExclusion HDRDVPolicy = "none"
	// HDRDVPolicyIncludeHDR allows HDR and DV profile 7/8 (DV profile 5 rejected at probe time)
	HDRDVPolicyIncludeHDR HDRDVPolicy = "hdr"
	// HDRDVPolicyIncludeHDRDV allows all content including all DV profiles - no filtering
	HDRDVPolicyIncludeHDRDV HDRDVPolicy = "hdr_dv"
)

// EpisodeCountResolver provides episode count information from metadata.
// This interface allows the filter to get accurate episode counts without
// directly depending on the metadata service.
type EpisodeCountResolver interface {
	// GetTotalSeriesEpisodes returns the total number of episodes in a series
	GetTotalSeriesEpisodes() int
	// GetEpisodesForSeasons returns the total episodes across the specified seasons
	GetEpisodesForSeasons(seasons []int) int
}

// SeriesEpisodeResolver is a concrete implementation of EpisodeCountResolver
// that uses pre-fetched series episode data.
type SeriesEpisodeResolver struct {
	TotalEpisodes       int            // Total episodes across all seasons
	SeasonEpisodeCounts map[int]int    // Map of season number -> episode count
	SeasonNames         map[int]string // Map of season number -> metadata season name
}

// NewSeriesEpisodeResolver creates a resolver from season episode counts.
// seasonCounts is a map of season number to episode count.
func NewSeriesEpisodeResolver(seasonCounts map[int]int) *SeriesEpisodeResolver {
	total := 0
	for _, count := range seasonCounts {
		total += count
	}
	return &SeriesEpisodeResolver{
		TotalEpisodes:       total,
		SeasonEpisodeCounts: seasonCounts,
	}
}

// WithSeasonNames records metadata season names ("The Final Season",
// "Entertainment District Arc"), used to place anime releases that name their
// season instead of numbering it.
func (r *SeriesEpisodeResolver) WithSeasonNames(names map[int]string) *SeriesEpisodeResolver {
	if r != nil && len(names) > 0 {
		r.SeasonNames = names
	}
	return r
}

func (r *SeriesEpisodeResolver) GetTotalSeriesEpisodes() int {
	if r == nil {
		return 0
	}
	return r.TotalEpisodes
}

func (r *SeriesEpisodeResolver) GetEpisodesForSeasons(seasons []int) int {
	if r == nil || r.SeasonEpisodeCounts == nil {
		return 0
	}
	total := 0
	for _, seasonNum := range seasons {
		if count, ok := r.SeasonEpisodeCounts[seasonNum]; ok {
			total += count
		}
	}
	return total
}

// Options contains the expected metadata for filtering results
type Options struct {
	Numbering           *models.EpisodeNumbering `json:"numbering,omitempty"`
	TitleID             string                   // Selected title identity for verified anthology episode aliases.
	ExpectedTitle       string
	ExpectedYear        int
	ExpectedCountry     string      // Original production country; normalized before comparison
	EpisodeAirYear      int         // Year the target episode aired (allows results tagged with this year)
	SeasonPremiereYear  int         // Premiere year of the requested season only.
	IsMovie             bool        // true for movies, false for TV shows
	MaxSizeMovieGB      float64     // Maximum size in GB for movies (0 = no limit)
	MaxSizeEpisodeGB    float64     // Maximum size in GB for episodes (0 = no limit)
	MaxResolution       string      // Maximum resolution (e.g., "720p", "1080p", "2160p", empty = no limit)
	HDRDVPolicy         HDRDVPolicy // HDR/DV inclusion policy
	AlternateTitles     []string
	RequiredTerms       []string             // Terms where at least one must match for a result to be kept
	FilterOutTerms      []string             // Terms to filter out from results (case-insensitive match in title)
	TotalSeriesEpisodes int                  // Deprecated: use EpisodeResolver instead
	EpisodeResolver     EpisodeCountResolver // Resolver for accurate episode counts from metadata
	// Target episode filtering (for TV shows)
	TargetSeason          int    // Target season number (e.g., 22 for S22E68)
	TargetEpisode         int    // Target episode number within season (e.g., 68 for S22E68)
	TargetAbsoluteEpisode int    // Target absolute episode number for anime (e.g., 1153 for One Piece)
	IsAnime               bool   // True when metadata identifies the series as anime
	IsDaily               bool   // True for daily shows (talk shows, news) - filter by date
	TargetAirDate         string // For daily shows: air date in YYYY-MM-DD format
	// SeasonPacksOnly rejects single-episode (and partial multi-episode)
	// releases for a season-only target. Used by "Download Season", where every
	// episode of the season is resolved from the one selected release.
	SeasonPacksOnly bool
}

// NormalizeCountryCode canonicalizes ISO 3166 alpha-2/alpha-3 values and the
// release-scene UK alias to the ISO alpha-2 form used for comparisons.
func NormalizeCountryCode(value string) string {
	compact := strings.ToUpper(strings.Join(strings.FieldsFunc(strings.TrimSpace(value), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), ""))
	if compact == "" {
		return ""
	}
	switch compact {
	case "UNITEDKINGDOM", "GREATBRITAIN":
		compact = "GB"
	case "UNITEDSTATES", "UNITEDSTATESOFAMERICA":
		compact = "US"
	case "AUSTRALIA":
		compact = "AU"
	case "NEWZEALAND":
		compact = "NZ"
	case "CANADA":
		compact = "CA"
	}
	region, err := language.ParseRegion(compact)
	if err != nil {
		return compact
	}
	return region.Canonicalize().String()
}

// resolutionToNumeric converts a resolution string to a numeric value for comparison.
// Higher values = higher resolution. Returns 0 for unknown resolutions.
func resolutionToNumeric(res string) int {
	res = strings.ToLower(res)
	switch res {
	case "480p":
		return 480
	case "576p":
		return 576
	case "720p":
		return 720
	case "1080p":
		return 1080
	case "1440p":
		return 1440
	case "2160p", "4k", "uhd":
		return 2160
	case "4320p", "8k":
		return 4320
	default:
		return 0
	}
}

// resolutionToString converts a numeric resolution back to a display string.
func resolutionToString(res int) string {
	switch res {
	case 480:
		return "480p"
	case 576:
		return "576p"
	case 720:
		return "720p"
	case 1080:
		return "1080p"
	case 1440:
		return "1440p"
	case 2160:
		return "2160p"
	case 4320:
		return "4320p"
	default:
		return ""
	}
}

// extractResolutionFromTitle extracts resolution from the title using simple string matching.
// This is a fallback for when parsett doesn't detect resolution (e.g., underscore-separated titles).
func extractResolutionFromTitle(title string) int {
	// Check for 8K (highest priority)
	if resolution4320Pattern.MatchString(title) {
		return 4320
	}
	// Check for 4K/UHD
	if resolution2160Pattern.MatchString(title) {
		return 2160
	}
	// Check for 1440p
	if resolution1440Pattern.MatchString(title) {
		return 1440
	}
	// Check for 1080p
	if resolution1080Pattern.MatchString(title) {
		return 1080
	}
	// Check for 720p
	if resolution720Pattern.MatchString(title) {
		return 720
	}
	// Check for 576p (PAL)
	if resolution576Pattern.MatchString(title) {
		return 576
	}
	// Check for 480p (NTSC)
	if resolution480Pattern.MatchString(title) {
		return 480
	}

	return 0
}

// FilteredResult holds a result with its pass/fail status and rejection reason.
type FilteredResult struct {
	Result       models.NZBResult
	Passed       bool
	RejectReason string
	SizeExceeded bool
}

// Results filters NZB search results based on parsed title information
// For movies: filters by title similarity (90%+) and year (±1 year)
// For TV shows: filters by title similarity (90%+) only
func Results(results []models.NZBResult, opts Options) []models.NZBResult {
	detailed := ResultsWithDetails(results, opts)
	passed := make([]models.NZBResult, 0, len(detailed))
	for _, fr := range detailed {
		if fr.Passed {
			passed = append(passed, fr.Result)
		}
	}
	return passed
}

var germanTransliterator = strings.NewReplacer(
	"ä", "ae", "ö", "oe", "ü", "ue", "Ä", "Ae", "Ö", "Oe", "Ü", "Ue", "ß", "ss", "ẞ", "SS",
)
