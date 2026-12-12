package filter

import (
	"fmt"
	"html"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/mozillazg/go-unidecode"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"

	"novastream/internal/mediaidentity"
	"novastream/internal/mediaresolve"
	"novastream/models"
	"novastream/utils/parsett"
	"novastream/utils/similarity"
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

// filteredResult holds a result with its HDR status for sorting
type filteredResult struct {
	result     models.NZBResult
	hasHDR     bool
	hdrFormats []string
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

// ResultsWithDetails filters NZB search results and returns all results with pass/fail status
// and rejection reasons. This is the detailed version of Results() used by the search tester.
func ResultsWithDetails(results []models.NZBResult, opts Options) []FilteredResult {
	if len(results) == 0 {
		return nil
	}
	if opts.SeasonPacksOnly && !opts.IsMovie {
		// Season-only queries are parsed with a default E01 (Stremio stream IDs
		// need an episode); a season-pack search targets the whole season.
		opts.TargetEpisode = 0
	}

	// Don't filter if we don't have an expected title
	if strings.TrimSpace(opts.ExpectedTitle) == "" {
		out := make([]FilteredResult, len(results))
		for i, r := range results {
			out[i] = FilteredResult{Result: r, Passed: true}
		}
		return out
	}

	mediaType := "series"
	if opts.IsMovie {
		mediaType = "movie"
	}

	log.Printf("[filter] Filtering %d results with expected title=%q, year=%d, mediaType=%s",
		len(results), opts.ExpectedTitle, opts.ExpectedYear, mediaType)

	// BATCH PARSING: Parse all titles in one Python subprocess call
	titles := make([]string, len(results))
	candidateTitles := normalizeCandidateTitles(opts.ExpectedTitle, opts.AlternateTitles)
	if !opts.IsMovie {
		candidateTitles = mediaidentity.UnscopedReleaseTitles(candidateTitles, opts.ExpectedTitle, opts.TitleID, opts.TargetSeason, opts.TargetEpisode, opts.Numbering)
	}

	for i, result := range results {
		titles[i] = result.Title
	}

	parsedMap, err := parsett.ParseTitleBatch(titles)
	if err != nil {
		log.Printf("[filter] Batch parsing failed: %v - falling back to keeping all results", err)
		out := make([]FilteredResult, len(results))
		for i, r := range results {
			out[i] = FilteredResult{Result: r, Passed: true}
		}
		return out
	}

	detailed := make([]FilteredResult, 0, len(results))
	compiledRequiredTerms := CompileTerms(opts.RequiredTerms)
	compiledFilterOutTerms := CompileTerms(opts.FilterOutTerms)
	expectedFormulaOneTerms := formulaOneEventTerms(opts.ExpectedTitle)

	reject := func(result models.NZBResult, reason string) {
		detailed = append(detailed, FilteredResult{Result: result, Passed: false, RejectReason: reason})
	}

	for i, result := range results {
		skipNameFiltering := result.ServiceType == models.ServiceTypeDebrid && result.Attributes[SkipNameFilteringAttribute] == "true"
		if len(compiledRequiredTerms) > 0 && !MatchesAnyTerm(result.Title, compiledRequiredTerms) {
			reason := "missing required terms"
			log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
			reject(result, reason)
			continue
		}

		// Check filter out terms first (before parsing)
		if matchedTerm := MatchedTerm(result.Title, compiledFilterOutTerms); matchedTerm != "" {
			reason := fmt.Sprintf("matches filter-out term '%s'", matchedTerm)
			log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
			reject(result, reason)
			continue
		}

		// A daily release may use either a date or S##E##, but an explicit date is
		// authoritative. Never let a matching episode code rescue a release that
		// names a different broadcast date.
		hasDailyDate := false
		if !skipNameFiltering && opts.IsDaily && opts.TargetAirDate != "" {
			if year, month, day, hasExplicitDate := mediaresolve.ParseDailyDate(result.Title); hasExplicitDate {
				candidateDate := fmt.Sprintf("%04d-%02d-%02d", year, month, day)
				if !mediaresolve.CandidateMatchesDailyDate(result.Title, opts.TargetAirDate, 0) {
					reason := fmt.Sprintf("explicit air date %s does not match target %s", candidateDate, opts.TargetAirDate)
					log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
					reject(result, reason)
					continue
				}
				hasDailyDate = true
			}
		}

		// Get the parsed result from the batch
		parsed := parsedMap[result.Title]
		if parsed == nil {
			log.Printf("[filter] Failed to parse title %q - keeping result", result.Title)
			// Keep results we can't parse to avoid false negatives
			detailed = append(detailed, FilteredResult{Result: result, Passed: true})
			continue
		}

		// Ensure attributes map is initialized early (needed for year match tagging)
		attributes := make(map[string]string, len(result.Attributes)+8)
		for key, value := range result.Attributes {
			attributes[key] = value
		}
		result.Attributes = attributes
		if attributes["mappedCatalogEpisode"] != "" {
			attributes["targetSeason"] = strconv.Itoa(opts.TargetSeason)
			attributes["targetEpisode"] = strconv.Itoa(opts.TargetEpisode)
			attributes["targetEpisodeCode"] = fmt.Sprintf("S%02dE%02d", opts.TargetSeason, opts.TargetEpisode)
			delete(attributes, "absoluteEpisodeNumber")
			delete(attributes, "targetAbsoluteEpisode")
			if opts.TargetAbsoluteEpisode > 0 {
				attributes["absoluteEpisodeNumber"] = strconv.Itoa(opts.TargetAbsoluteEpisode)
			}
		}
		delete(attributes, "mappedCatalogEpisode")
		delete(attributes, "mappedCatalogNumbering")
		delete(attributes, "episodeMappingSource")
		delete(attributes, "episodeSelectionAliases")

		// Revalidate these context-dependent year exceptions on every filtering pass.
		delete(result.Attributes, "episodeSeasonYearMatch")
		delete(result.Attributes, "episodeMappedYearMatch")

		// Log parsed info for first few results
		if i < 5 {
			log.Printf("[filter] Parsed result[%d]: Title=%q -> ParsedTitle=%q, Year=%d, Seasons=%v, Episodes=%v, Complete=%v",
				i, result.Title, parsed.Title, parsed.Year, parsed.Seasons, parsed.Episodes, parsed.Complete)
		}

		isCompletePack := parsed.Complete
		episodeOpts := opts
		if skipNameFiltering {
			// Do not present filename-derived identity as verified metadata.
			for _, key := range []string{"titleMatch", "yearMatch", "episodeReleaseYear", "episodeYearMatch", "episodeAirYearMatch"} {
				delete(result.Attributes, key)
			}
		} else {
			// A provider title alias is valid only within its verified season.
			mapped, mappedRelease := releaseMappingForResult(opts, parsed)
			if mapped.ReleaseTitle == "" {
				mapped.ReleaseTitle = opts.ExpectedTitle
			}
			releaseTitles := candidateTitles
			if mappedRelease {
				releaseTitles = append(append([]string(nil), candidateTitles...), mapped.ReleaseTitle)
			}
			// ptt-go reads a year that ends the title ("Paris 2024", "2012") as
			// the release year. Put it back when the title with it is one of the
			// expected titles.
			if title, ok := titleWithParsedYear(parsed, releaseTitles); ok {
				parsedCopy := *parsed
				parsedCopy.Title = title
				parsed = &parsedCopy
			}
			name := strings.TrimSpace(strings.TrimSuffix(parsed.Title, " *"))
			if title := nameInMultiNameRelease(result.Title, releaseTitles, opts.IsMovie, opts.ExpectedYear); title != "" {
				name = title
			}
			if name != parsed.Title {
				parsedCopy := *parsed
				parsedCopy.Title = name
				parsed = &parsedCopy
			}
			// Check title similarity
			titleSim, matchedTitle := bestTitleSimilarityForMedia(releaseTitles, parsed.Title, opts.IsMovie, result.Title)
			if i < 5 {
				ref := opts.ExpectedTitle
				if matchedTitle != "" {
					ref = matchedTitle
				}
				log.Printf("[filter] Title similarity: %q vs %q = %.2f%%",
					ref, parsed.Title, titleSim*100)
			}

			if titleSim < MinTitleSimilarity {
				reason := fmt.Sprintf("title similarity %.0f%% < %.0f%% (parsed: '%s')", titleSim*100, MinTitleSimilarity*100, parsed.Title)
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}
			if missesTitleYear(result.Title, parsed.Title, matchedTitle, opts.ExpectedYear) {
				reason := fmt.Sprintf("title lacks the year in expected title %q (parsed: '%s')", matchedTitle, parsed.Title)
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}
			titleIdentityStrong := isStrongTitleIdentity(parsed.Title, matchedTitle, titleSim)
			if !titleIdentityStrong && rawTitleHasStrongIdentity(result.Title, matchedTitle) {
				titleIdentityStrong = true
			}
			if titleIdentityStrong {
				result.Attributes["titleMatch"] = "strong"
			} else {
				result.Attributes["titleMatch"] = "loose"
			}

			expectedCountry := NormalizeCountryCode(opts.ExpectedCountry)
			releaseCountry := NormalizeCountryCode(parsed.Country)
			if expectedCountry != "" {
				result.Attributes["expectedCountry"] = expectedCountry
			}
			if expectedCountry != "" && releaseCountry != "" {
				result.Attributes["releaseCountry"] = releaseCountry
				if releaseCountry != expectedCountry {
					reason := fmt.Sprintf("explicit country %s does not match expected %s", strings.ToUpper(parsed.Country), expectedCountry)
					log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
					reject(result, reason)
					continue
				}
				result.Attributes["countryMatch"] = "true"
			}

			// ptt-go does not recognize some common anime absolute formats, such as
			// "Title-01" and "Title 01". Recover a lone numeric suffix after the
			// matched series title before applying title-extension and episode checks.
			inferredAbsoluteEpisode := false
			if !opts.IsMovie && opts.TargetAbsoluteEpisode > 0 && len(parsed.Episodes) == 0 {
				if episode, ok := trailingAbsoluteEpisode(parsed.Title, matchedTitle); ok {
					parsedCopy := *parsed
					parsedCopy.Episodes = []int{episode}
					parsed = &parsedCopy
					inferredAbsoluteEpisode = true
				}
			}

			if !opts.IsMovie {
				if episodes, ok := recoverEpisodeRange(result.Title, parsed.Episodes); ok {
					parsedCopy := *parsed
					parsedCopy.Episodes = episodes
					parsed = &parsedCopy
				}
			}
			if hasNonVideoMarker(result.Title, matchedTitle) {
				reason := "result is reading material, not a video release"
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}

			if !opts.IsMovie && opts.TargetSeason > 0 && (opts.TargetEpisode > 0 || opts.TargetAbsoluteEpisode > 0) && hasEpisodeSideContentMarker(result.Title, matchedTitle) {
				reason := "result is side content, not a regular series episode"
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}
			if !opts.IsMovie && opts.IsAnime && opts.TargetSeason > 0 && len(parsed.Seasons) == 0 {
				if installment, ok := animeReleaseInstallment(parsed.Title, opts.ExpectedTitle, parsed.Episodes, opts.EpisodeResolver); ok {
					reason := ""
					switch {
					case installment.season == 0:
						if opts.TargetSeason == 1 {
							reason = fmt.Sprintf("release names a later installment (%q) but target is S01", installment.marker)
						}
					case installment.season != opts.TargetSeason:
						reason = fmt.Sprintf("release names season %d (%q) but target is S%02d", installment.season, installment.marker, opts.TargetSeason)
					case installment.laterPart:
						reason = fmt.Sprintf("release restarts numbering for a later part of season %d (%q); its offset is unknown", installment.season, installment.marker)
					case !intSliceContains(parsed.Episodes, opts.TargetAbsoluteEpisode) || opts.TargetAbsoluteEpisode == 0:
						// Episodes count within the named season, not from the series start.
						parsedCopy := *parsed
						parsedCopy.Seasons = []int{installment.season}
						parsed = &parsedCopy
					}
					if reason != "" {
						log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
						reject(result, reason)
						continue
					}
				}
			}
			if !opts.IsMovie && !inferredAbsoluteEpisode && isSeriesPrefixExtensionMismatch(parsed.Title, matchedTitle, opts.IsAnime) {
				reason := fmt.Sprintf("parsed title %q extends expected title %q", parsed.Title, matchedTitle)
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}
			if len(expectedFormulaOneTerms) > 0 && !formulaOneEventTermsMatch(result.Title, expectedFormulaOneTerms) {
				reason := fmt.Sprintf("missing Formula 1 event terms %v", expectedFormulaOneTerms)
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}

			// Filter by media type using season/episode/volume detection
			// TV shows have seasons/episodes/volumes or are marked as complete packs, movies don't
			// Volumes are common in anime DVD/BD releases (e.g., "Vol 01", "Vol.1-6")
			// ptt-go reads a number-only movie title ("1917", "300") as an
			// episode number. That number is the title, not a TV pattern.
			if opts.IsMovie && episodesAreTitleNumbers(parsed, matchedTitle, opts.ExpectedYear) {
				parsedCopy := *parsed
				parsedCopy.Episodes = nil
				parsed = &parsedCopy
			}
			hasTVPattern := len(parsed.Seasons) > 0 || len(parsed.Episodes) > 0 || len(parsed.Volumes) > 0
			hasEpisodeResolver := opts.EpisodeResolver != nil

			if opts.IsMovie && hasTVPattern {
				reason := fmt.Sprintf("movie result has TV pattern (S%v E%v)", parsed.Seasons, parsed.Episodes)
				log.Printf("[filter] Rejecting %q: searching for movie but result has TV pattern (seasons=%v, episodes=%v, volumes=%v)",
					result.Title, parsed.Seasons, parsed.Episodes, parsed.Volumes)
				reject(result, reason)
				continue
			}

			formulaOneEventYear, formulaOneEventNumbers, hasFormulaOneEventInfo := parseFormulaOneEvents(result.Title)
			hasFormulaOneEvent := !opts.IsMovie && hasFormulaOneEventInfo && formulaOneEventYear == opts.TargetSeason && intSliceContains(formulaOneEventNumbers, opts.TargetEpisode)

			if !opts.IsMovie && hasFormulaOneEventInfo && formulaOneEventYear == opts.TargetSeason && opts.TargetEpisode > 0 && !intSliceContains(formulaOneEventNumbers, opts.TargetEpisode) {
				reason := fmt.Sprintf("Formula 1 event %v does not match target S%04dE%02d", formulaOneEventNumbers, opts.TargetSeason, opts.TargetEpisode)
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}

			if !opts.IsMovie && !hasTVPattern && !isCompletePack && !hasDailyDate && !hasFormulaOneEvent &&
				(!hasEpisodeResolver || !isPlausibleEpisodeLessPack(result.Title, parsed.Title, matchedTitle)) {
				reason := "no episode info or credible series-pack marker for TV show"
				log.Printf("[filter] Rejecting %q: searching for TV show but result has no season/episode info",
					result.Title)
				reject(result, reason)
				continue
			}

			// Target episode filtering for TV shows
			// This rejects season packs and episodes that obviously can't contain the target episode
			// Skip this check for daily shows with matching dates - they use date-based matching instead
			if !opts.IsMovie && (opts.TargetSeason > 0 || opts.TargetEpisode > 0 || opts.TargetAbsoluteEpisode > 0) && !hasDailyDate && !hasFormulaOneEvent {
				// Episodes and packs of the known anthology season use provider
				// numbering. Other seasons and multi-season packs stay unchanged.
				if mappedRelease {
					episodeOpts.TargetSeason = mapped.Season
					episodeOpts.TargetEpisode = mapped.Episode
					episodeOpts.TargetAbsoluteEpisode = mapped.AbsoluteEpisode
					episodeOpts.EpisodeResolver = NewSeriesEpisodeResolver(map[int]int{mapped.Season: mapped.SeasonEpisodeCount})
				}
				if rejected, reason := shouldRejectByTargetEpisode(result.Title, parsed, episodeOpts); rejected {
					log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
					reject(result, reason)
					continue
				}
				if mappedRelease {
					// File-selection hints follow the release's numbering; the
					// selected title and history episode remain in TMDB order.
					result.Attributes["targetSeason"] = strconv.Itoa(mapped.Season)
					result.Attributes["targetEpisode"] = strconv.Itoa(mapped.Episode)
					result.Attributes["targetEpisodeCode"] = fmt.Sprintf("S%02dE%02d", mapped.Season, mapped.Episode)
					delete(result.Attributes, "absoluteEpisodeNumber")
					delete(result.Attributes, "targetAbsoluteEpisode")
					result.Attributes["mappedCatalogNumbering"] = models.EpisodeNumberingKey(opts.Numbering)
					result.Attributes["mappedCatalogEpisode"] = fmt.Sprintf("S%02dE%02d", opts.TargetSeason, opts.TargetEpisode)
					result.Attributes["episodeMappingSource"] = mapped.Source
					if mapped.AbsoluteEpisode > 0 {
						result.Attributes["absoluteEpisodeNumber"] = strconv.Itoa(mapped.AbsoluteEpisode)
					}
				}
			}

			if opts.SeasonPacksOnly && !opts.IsMovie {
				if rejected, reason := shouldRejectNonSeasonPack(parsed, isCompletePack, hasDailyDate, episodeOpts); rejected {
					log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
					reject(result, reason)
					continue
				}
			}

			// Check year for all media types (movies and series)
			if opts.ExpectedYear > 0 {
				parsedYear := releaseYearOutsideTitle(result.Title, parsed.Year, opts.IsMovie, titleYears([]string{opts.ExpectedTitle, matchedTitle}, opts.ExpectedYear))
				if parsedYear == 0 {
					parsedYear = matchingYearFromRange(result.Title, opts.ExpectedYear)
				}
				if parsedYear > 0 {
					yearDiff := abs(opts.ExpectedYear - parsedYear)
					seriesYearMatch := yearDiff <= MaxYearDifference
					// Also accept if the parsed year matches the episode's air year (±1)
					// This handles shows where S02 airs years after the series premiere
					episodeYearMatch := opts.EpisodeAirYear > 0 && abs(opts.EpisodeAirYear-parsedYear) <= MaxYearDifference
					seasonYearMatch := !opts.IsMovie && opts.TargetSeason > 0 && opts.SeasonPremiereYear > 0 && abs(opts.SeasonPremiereYear-parsedYear) <= MaxYearDifference
					formulaOneSeasonYearMatch := hasFormulaOneEvent && opts.TargetSeason > 1900 && parsedYear == opts.TargetSeason
					mappedYearMatch := mappedRelease && mapped.Year > 0 && parsedYear == mapped.Year
					if yearDiff > MaxYearDifference && !episodeYearMatch && !seasonYearMatch && !formulaOneSeasonYearMatch && !mappedYearMatch {
						reason := fmt.Sprintf("year difference %d > %d (expected: %d, got: %d)", yearDiff, MaxYearDifference, opts.ExpectedYear, parsedYear)
						log.Printf("[filter] Rejecting %q: %s, episodeAirYear: %d",
							result.Title, reason, opts.EpisodeAirYear)
						reject(result, reason)
						continue
					}
					if !titleIdentityStrong {
						reason := fmt.Sprintf("matched year %d but title identity is loose (parsed: '%s', expected: '%s')", parsedYear, parsed.Title, matchedTitle)
						log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
						reject(result, reason)
						continue
					}
					if seriesYearMatch {
						result.Attributes["yearMatch"] = "true"
					}
					// A confirmed year is especially valuable for a targeted episode
					// search when a different series year also survives filtering. Preserve
					// the parsed year so ranking can make that decision over the complete
					// passed result set. Preserve accepted season and mapped years as
					// valid alternatives so ranking does not mistake them for reboots.
					if !opts.IsMovie && (opts.TargetEpisode > 0 || opts.TargetAbsoluteEpisode > 0 || opts.TargetAirDate != "") {
						result.Attributes["episodeReleaseYear"] = strconv.Itoa(parsedYear)
						if seasonYearMatch {
							result.Attributes["episodeSeasonYearMatch"] = "true"
						}
						if mappedYearMatch {
							result.Attributes["episodeMappedYearMatch"] = "true"
						}
						if seriesYearMatch {
							result.Attributes["episodeYearMatch"] = "true"
						} else if episodeYearMatch {
							result.Attributes["episodeAirYearMatch"] = "true"
						}
					}
					if episodeYearMatch && yearDiff > MaxYearDifference {
						log.Printf("[filter] Accepted %q: year %d matches episode air year %d (series year: %d)",
							result.Title, parsedYear, opts.EpisodeAirYear, opts.ExpectedYear)
					}
				} else {
					// Missing years are normal in release names, especially for TV
					// episodes. Keep them neutral; only an explicitly wrong parsed year
					// is rejected above.
					log.Printf("[filter] Could not parse year from title %q, keeping without year preference", result.Title)
				}
			}

		}

		// Normalize series pack metadata regardless of whether a size limit is
		// configured. The UI and ranking both need to know whether SizeBytes is
		// a pack total or the size of the selected playable file.
		if !opts.IsMovie && result.SizeBytes > 0 {
			normalizePackSizeMetadata(&result, parsed, isCompletePack, episodeOpts)
		}

		// Check size limits if configured
		if result.SizeBytes > 0 {
			sizeGB := float64(result.SizeBytes) / (1024 * 1024 * 1024)

			if opts.IsMovie && opts.MaxSizeMovieGB > 0 {
				if sizeGB > opts.MaxSizeMovieGB {
					reason := fmt.Sprintf("size %.1f GB > %.1f GB limit", sizeGB, opts.MaxSizeMovieGB)
					log.Printf("[filter] Rejecting %q: %s (movie)", result.Title, reason)
					reject(result, reason)
					detailed[len(detailed)-1].SizeExceeded = true
					continue
				}
			} else if !opts.IsMovie && opts.MaxSizeEpisodeGB > 0 {
				effectiveSizeGB := float64(result.EffectiveItemSizeBytes()) / (1024 * 1024 * 1024)
				// A pack total with no usable item count cannot be evaluated safely.
				if result.EpisodeCount == 0 && !result.SizePerFile && isCompletePack {
					effectiveSizeGB = 0
				}
				if effectiveSizeGB > opts.MaxSizeEpisodeGB {
					reason := fmt.Sprintf("size %.1f GB > %.1f GB limit", effectiveSizeGB, opts.MaxSizeEpisodeGB)
					log.Printf("[filter] Rejecting %q: %s (episode)", result.Title, reason)
					reject(result, reason)
					detailed[len(detailed)-1].SizeExceeded = true
					continue
				}
			}
		}

		// Check resolution limits if configured
		if opts.MaxResolution != "" {
			maxRes := resolutionToNumeric(opts.MaxResolution)
			var parsedRes int
			var resSource string
			if parsed.Resolution != "" {
				parsedRes = resolutionToNumeric(parsed.Resolution)
				resSource = parsed.Resolution
			}
			// Fallback: extract resolution from title if parsett didn't detect it
			if parsedRes == 0 {
				parsedRes = extractResolutionFromTitle(result.Title)
				if parsedRes > 0 {
					resSource = resolutionToString(parsedRes)
				}
			}
			if parsedRes == 0 && skipNameFiltering {
				resSource = result.Attributes["resolution"]
				parsedRes = resolutionToNumeric(resSource)
			}
			// Only filter if we can parse both resolutions
			if maxRes > 0 && parsedRes > 0 && parsedRes > maxRes {
				reason := fmt.Sprintf("resolution %s > %s limit", resSource, opts.MaxResolution)
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}
		}

		// Opaque filenames can still carry structured quality metadata.
		if skipNameFiltering && len(parsed.HDR) == 0 && result.Attributes["hdr"] != "" {
			parsedCopy := *parsed
			parsedCopy.HDR = strings.FieldsFunc(result.Attributes["hdr"], func(r rune) bool { return r == ',' || r == '|' })
			parsed = &parsedCopy
		}
		// Check HDR/DV status
		hasHDR := len(parsed.HDR) > 0
		hasDV := hasDolbyVision(parsed.HDR)

		// Apply HDR/DV policy filtering
		// "none" = exclude all HDR/DV (only SDR allowed)
		// "hdr" = allow SDR + HDR + DV with HDR fallback (DV profile 5 exclusion happens at probe time)
		// "hdr_dv" = allow everything (no filtering)
		switch opts.HDRDVPolicy {
		case HDRDVPolicyNoExclusion:
			// Exclude all HDR/DV content - only allow SDR
			if hasHDR || hasDV {
				reason := "HDR/DV policy excludes HDR content"
				log.Printf("[filter] Rejecting %q: %s", result.Title, reason)
				reject(result, reason)
				continue
			}
		case HDRDVPolicyIncludeHDR:
			// Allow SDR, HDR, and DV with HDR fallback
			// DV profile 5 (no HDR fallback) detection requires ffprobe and happens during prequeue
			// Text-based filtering can't reliably detect DV profile, so we allow all DV here
			// and let the probe phase reject incompatible profiles
		case HDRDVPolicyIncludeHDRDV:
			// Allow everything - no HDR/DV filtering
		}

		// Store HDR info in attributes for downstream sorting
		if result.Attributes == nil {
			result.Attributes = make(map[string]string)
		}
		if hasHDR {
			result.Attributes["hdr"] = strings.Join(parsed.HDR, ",")
			if hasDolbyVision(parsed.HDR) {
				result.Attributes["hasDV"] = "true"
			}
		}

		// Use parsed resolution from parsett (more accurate than scraper detection)
		// This fixes issues like "wolfmax4k" provider name triggering false 4K detection
		if parsed.Resolution != "" {
			result.Attributes["resolution"] = parsed.Resolution
		}

		// These explicit audio labels are common on Polish releases whose
		// indexer omits structured languages. Do not infer audio from PL.SUBS.
		if strings.TrimSpace(result.Attributes["languages"]) == "" && polishAudioReleasePattern.MatchString(result.Title) {
			result.Attributes["languages"] = "pol"
			result.Attributes["languageSource"] = "release audio label"
		}

		// Store additional parsed metadata for frontend badge display
		if parsed.Title != "" {
			result.Attributes["parsedTitle"] = parsed.Title
		}
		if parsed.Quality != "" {
			result.Attributes["quality"] = parsed.Quality
		}
		if parsed.Codec != "" {
			result.Attributes["codec"] = parsed.Codec
		}
		if len(parsed.Audio) > 0 {
			result.Attributes["audio"] = strings.Join(parsed.Audio, ",")
		}
		if len(parsed.Channels) > 0 {
			result.Attributes["channels"] = strings.Join(parsed.Channels, ",")
		}
		if parsed.BitDepth != "" {
			result.Attributes["bitDepth"] = parsed.BitDepth
		}
		if parsed.Group != "" {
			result.Attributes["group"] = parsed.Group
		}

		bindPackEpisodeAliases(&result, opts, parsed)

		// Result passed all filters
		detailed = append(detailed, FilteredResult{
			Result: result,
			Passed: true,
		})
	}

	passedCount := 0
	for _, fr := range detailed {
		if fr.Passed {
			passedCount++
		}
	}
	log.Printf("[filter] Filtered %d -> %d results (removed %d)",
		len(results), passedCount, len(results)-passedCount)

	return detailed
}

func normalizePackSizeMetadata(result *models.NZBResult, parsed *parsett.ParsedTitle, isCompletePack bool, opts Options) {
	if result == nil || parsed == nil || result.SizeBytes <= 0 {
		return
	}

	isMultiEpisodePack := len(parsed.Episodes) > 1
	isPack := isCompletePack || (len(parsed.Seasons) > 0 && len(parsed.Episodes) == 0) || isMultiEpisodePack
	_, hasFileIndex := result.Attributes["fileIndex"]
	if !isPack {
		return
	}

	episodeCount := 0
	if isMultiEpisodePack {
		episodeCount = len(parsed.Episodes)
	} else {
		episodeCount = getPackEpisodeCount(parsed.Seasons, isCompletePack, opts.EpisodeResolver, opts.TotalSeriesEpisodes)
	}
	result.EpisodeCount = episodeCount
	result.SizePerFile = hasFileIndex

	sizeGB := float64(result.SizeBytes) / (1024 * 1024 * 1024)
	if hasFileIndex {
		log.Printf("[filter] Pack uses per-file size: %q - %.2f GB/item, %d item(s)", result.Title, sizeGB, episodeCount)
	} else if episodeCount > 0 {
		effectiveGB := float64(result.EffectiveItemSizeBytes()) / (1024 * 1024 * 1024)
		log.Printf("[filter] Pack uses estimated item size: %q - %.2f GB total / %d item(s) = %.2f GB/item",
			result.Title, sizeGB, episodeCount, effectiveGB)
	} else {
		log.Printf("[filter] Pack size scope unresolved: %q - %.2f GB total with unknown item count", result.Title, sizeGB)
	}
}

// hasDolbyVision checks if the HDR formats include Dolby Vision
func hasDolbyVision(hdrFormats []string) bool {
	for _, format := range hdrFormats {
		lower := strings.ToLower(format)
		if lower == "dv" || lower == "dolby vision" || strings.Contains(lower, "dolby") {
			return true
		}
	}
	return false
}

// titleWithParsedYear returns the parsed title with the parsed year after it
// when that, and not the parsed title alone, is one of the expected titles
// ("Doctor Who" stays as parsed even with an alias "Doctor Who (2005)").
func titleWithParsedYear(parsed *parsett.ParsedTitle, titles []string) (string, bool) {
	if parsed.Year == 0 {
		return "", false
	}
	withYear := strings.TrimSpace(parsed.Title + " " + strconv.Itoa(parsed.Year))
	normalized, alone := normalizeForContainment(withYear), normalizeForContainment(parsed.Title)
	found := false
	for _, title := range titles {
		switch normalizeForContainment(title) {
		case alone:
			return "", false
		case normalized:
			found = true
		}
	}
	return withYear, found
}

// episodesAreTitleNumbers reports whether every parsed episode number is a word
// of both the parsed and the expected title, with no season or volume parsed.
// The release year also counts: after a year in the title the parser can read
// it as an episode ("Wonder.Woman.1984.2020").
func episodesAreTitleNumbers(parsed *parsett.ParsedTitle, expectedTitle string, expectedYear int) bool {
	if len(parsed.Episodes) == 0 || len(parsed.Seasons) > 0 || len(parsed.Volumes) > 0 {
		return false
	}
	words := func(title string) map[string]bool {
		set := map[string]bool{}
		for _, word := range strings.Fields(normalizeForContainment(title)) {
			set[word] = true
		}
		return set
	}
	inParsed, inExpected := words(parsed.Title), words(expectedTitle)
	for _, episode := range parsed.Episodes {
		if expectedYear > 0 && abs(episode-expectedYear) <= MaxYearDifference {
			continue
		}
		number := strconv.Itoa(episode)
		if !inParsed[number] || !inExpected[number] {
			return false
		}
	}
	return true
}

// missesTitleYear reports whether a release names the expected title without
// the year that is part of it ("Blade Runner" for "Blade Runner 2099"). A year
// that fits the expected year only tells same-named titles apart, as does one
// in brackets, so releases may leave it out.
func missesTitleYear(releaseTitle, parsedTitle, matchedTitle string, expectedYear int) bool {
	if expectedYear <= 0 || strings.HasSuffix(matchedTitle, ")") || strings.HasSuffix(matchedTitle, "]") {
		return false
	}
	expected := normalizeForContainment(matchedTitle)
	base := stripTrailingTitleYear(expected)
	if base == expected || stripLeadingTitleArticle(normalizeForContainment(parsedTitle)) != stripLeadingTitleArticle(base) {
		return false
	}
	titleYear := expected[len(expected)-4:]
	if year, err := strconv.Atoi(titleYear); err != nil || abs(year-expectedYear) <= MaxYearDifference {
		return false
	}
	return !slices.Contains(yearWordPattern.FindAllString(releaseTitle, -1), titleYear)
}

// titleYears returns the year-like numbers that are part of the titles
// themselves ("Blade Runner 2099", "1923", "2001: A Space Odyssey"). A year
// that also fits the expected year ("Doctor Who (2005)") is left out: in a
// release name it still marks the release year.
func titleYears(titles []string, expectedYear int) map[int]bool {
	years := map[int]bool{}
	for _, title := range titles {
		for _, token := range yearWordPattern.FindAllString(title, -1) {
			if year, err := strconv.Atoi(token); err == nil && abs(year-expectedYear) > MaxYearDifference {
				years[year] = true
			}
		}
	}
	return years
}

// releaseYearOutsideTitle returns the release year to check. The parser reads
// a year that is part of the title as the release year, which then fails the
// year check on every release of that title. Such a year is ignored, and the
// first other year in the release name is used instead (0 when there is none).
func releaseYearOutsideTitle(releaseTitle string, parsedYear int, isMovie bool, inTitle map[int]bool) int {
	if parsedYear == 0 || !inTitle[parsedYear] {
		return parsedYear
	}
	seen := 0
	for _, token := range yearWordPattern.FindAllString(releaseTitle, -1) {
		year, err := strconv.Atoi(token)
		if err != nil {
			continue
		}
		if !inTitle[year] {
			return year
		}
		// A movie's title year named twice ("1984.1984") is also the release
		// year. In a series the repeat can be an episode name ("1923.S01E01.1923").
		if isMovie && year == parsedYear {
			seen++
		}
	}
	if seen > 1 {
		return parsedYear
	}
	return 0
}

func matchingYearFromRange(title string, expectedYear int) int {
	for _, match := range yearRangePattern.FindAllStringSubmatch(title, -1) {
		if len(match) < 3 {
			continue
		}
		start, startErr := strconv.Atoi(match[1])
		end, endErr := strconv.Atoi(match[2])
		if startErr != nil || endErr != nil {
			continue
		}
		if start > end {
			start, end = end, start
		}
		if expectedYear >= start && expectedYear <= end {
			return expectedYear
		}
	}
	return 0
}

// dvProfile78Regex matches DV profile 7 or 8 patterns (e.g., "DV P7", "DoVi P8", "Dolby Vision P07")
var dvProfile78Regex = regexp.MustCompile(`(?i)(dv|dovi|dolby\s*vision)\s*p?0?[78]`)

// hasDVProfile78 checks if the HDR formats include DV profile 7 or 8
// These profiles have an HDR10/HDR10+ fallback layer for non-DV displays
func hasDVProfile78(hdrFormats []string) bool {
	for _, format := range hdrFormats {
		if dvProfile78Regex.MatchString(format) {
			return true
		}
	}
	return false
}

// hasNonDVHDR checks if there's HDR content that isn't Dolby Vision
// (e.g., HDR10, HDR10+, HLG)
func hasNonDVHDR(hdrFormats []string) bool {
	for _, format := range hdrFormats {
		lower := strings.ToLower(format)
		// Skip DV formats
		if lower == "dv" || lower == "dolby vision" || strings.Contains(lower, "dolby") || strings.Contains(lower, "dovi") {
			continue
		}
		// Check for other HDR formats
		if strings.Contains(lower, "hdr") || lower == "hlg" {
			return true
		}
	}
	return false
}

// ShouldFilter determines if filtering should be applied based on the title
func ShouldFilter(title string) bool {
	return strings.TrimSpace(title) != ""
}

func normalizeCandidateTitles(primary string, alternates []string) []string {
	seen := make(map[string]struct{})
	var titles []string
	add := func(value string) {
		trimmed := strings.TrimSpace(html.UnescapeString(value))
		if trimmed == "" {
			return
		}
		lowered := strings.ToLower(trimmed)
		if _, exists := seen[lowered]; exists {
			return
		}
		seen[lowered] = struct{}{}
		titles = append(titles, trimmed)
	}
	addWithRomanization := func(value string) {
		add(value)
		if unbranded := stripReleaseBrandPrefix(value); unbranded != "" {
			add(unbranded)
		}
		if romanized := romanizeJapanese(value); romanized != "" {
			add(romanized)
		}
		// Release names spell German umlauts out ("Phönix" -> "Phoenix");
		// stripping the marks ("Phonix") would not match them.
		if german := GermanTransliteration(value); german != value {
			add(german)
		}
	}
	addFormulaOneAlias := func(value string) {
		normalized := normalizeFormulaOneTitle(value)
		switch normalized {
		case "formula 1":
			add("F1")
			add("Formula")
			add("Formula1")
		case "f1":
			add("Formula 1")
			add("Formula1")
		}
		if normalized != "formula 1" && normalized != "f1" && len(formulaOneEventTerms(value)) > 0 {
			add("Formula 1")
			add("Formula1")
			add("F1")
			add("Formula")
		}
	}
	addWithRomanization(primary)
	addFormulaOneAlias(primary)
	for _, alt := range alternates {
		addWithRomanization(alt)
		addFormulaOneAlias(alt)
	}
	return titles
}

var germanTransliterator = strings.NewReplacer(
	"ä", "ae", "ö", "oe", "ü", "ue", "Ä", "Ae", "Ö", "Oe", "Ü", "Ue", "ß", "ss", "ẞ", "SS",
)

// GermanTransliteration spells out German umlauts and ß the way release
// names do ("Orden des Phönix" -> "Orden des Phoenix"). Other characters are
// left alone.
func GermanTransliteration(value string) string {
	return germanTransliterator.Replace(norm.NFC.String(value))
}

func romanizeJapanese(value string) string {
	if !containsJapaneseRune(value) {
		return ""
	}
	romanized := strings.TrimSpace(unidecode.Unidecode(value))
	if romanized == "" {
		return ""
	}
	romanized = strings.Join(strings.Fields(romanized), " ")
	if romanized == "" {
		return ""
	}
	return romanized
}

func containsJapaneseRune(value string) bool {
	for _, r := range value {
		switch {
		case unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Han):
			return true
		case r >= 0xFF66 && r <= 0xFF9D: // Half-width Katakana
			return true
		}
	}
	return false
}

func bestTitleSimilarity(candidates []string, parsedTitle string, rawTitle ...string) (float64, string) {
	return bestTitleSimilarityForMedia(candidates, parsedTitle, false, rawTitle...)
}

func bestTitleSimilarityForMedia(candidates []string, parsedTitle string, isMovie bool, rawTitle ...string) (float64, string) {
	if len(candidates) == 0 {
		return 0.0, ""
	}
	var (
		bestScore     float64
		bestCandidate string
	)

	parsedTitles := parsedTitleVariants(parsedTitle)
	for _, raw := range rawTitle {
		for _, variant := range rawTitlePrefixVariants(raw) {
			parsedTitles = appendUniqueTitleVariant(parsedTitles, variant)
		}
	}

	for _, candidate := range candidates {
		normalizedCandidate := normalizeForContainment(candidate)
		for _, parsedVariant := range parsedTitles {
			if isMovie && movieInstallmentMismatch(parsedVariant, candidate) {
				continue
			}
			score := similarity.Similarity(candidate, parsedVariant)

			// Also check containment: if one title contains the other as a whole word/phrase,
			// consider it a high-confidence match. This handles cases like:
			// - "F1 The Movie" contains "F1" (TMDB original title)
			// - "The Matrix Reloaded" contains "Matrix Reloaded"
			normalizedParsed := normalizeForContainment(parsedVariant)
			if containmentScore := titleContainmentScore(normalizedParsed, normalizedCandidate); containmentScore > score {
				score = containmentScore
			}

			if score > bestScore {
				bestScore = score
				bestCandidate = candidate
			}
		}
	}
	return bestScore, bestCandidate
}

func appendUniqueTitleVariant(variants []string, value string) []string {
	value = strings.TrimSpace(html.UnescapeString(value))
	if value == "" {
		return variants
	}
	key := strings.ToLower(value)
	for _, existing := range variants {
		if strings.ToLower(strings.TrimSpace(existing)) == key {
			return variants
		}
	}
	return append(variants, value)
}

func rawTitlePrefixVariants(title string) []string {
	normalized := normalizeForContainment(title)
	fields := strings.Fields(normalized)
	if len(fields) < 2 {
		return nil
	}

	cut := len(fields)
	for i := 0; i < len(fields); i++ {
		if isReleaseBoundaryToken(fields, i) {
			cut = i
			break
		}
	}
	if cut < 2 || cut >= len(fields) {
		return nil
	}

	prefix := strings.Join(fields[:cut], " ")
	if strings.TrimSpace(prefix) == "" {
		return nil
	}
	return []string{prefix}
}

func isReleaseBoundaryToken(fields []string, idx int) bool {
	token := fields[idx]
	if episodeCodeTokenPattern.MatchString(token) || seasonOnlyTokenPattern.MatchString(token) {
		return true
	}
	if idx > 0 && yearTokenPattern.MatchString(token) {
		return true
	}
	if isReleaseDateTokenSequence(fields, idx) {
		return true
	}
	if _, skip := releaseBoundaryTokens[token]; skip {
		return true
	}
	if _, tag := releaseLanguageTags[token]; tag && idx > 0 && idx+1 < len(fields) {
		next := fields[idx+1]
		_, boundary := releaseBoundaryTokens[next]
		_, language := releaseLanguageTags[next]
		return boundary || language || next == "dl" || next == "ml" || yearTokenPattern.MatchString(next)
	}
	return false
}

func isReleaseDateTokenSequence(fields []string, idx int) bool {
	if idx+2 >= len(fields) {
		return false
	}
	year, err := strconv.Atoi(fields[idx])
	if err != nil || year < 1900 || year > 2100 {
		return false
	}
	month, err := strconv.Atoi(fields[idx+1])
	if err != nil || month < 1 || month > 12 {
		return false
	}
	day, err := strconv.Atoi(fields[idx+2])
	if err != nil || day < 1 || day > 31 {
		return false
	}
	return true
}

func parsedTitleVariants(title string) []string {
	seen := make(map[string]struct{})
	var variants []string
	add := func(value string) {
		value = strings.TrimSpace(html.UnescapeString(value))
		if value == "" {
			return
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		variants = append(variants, value)
	}

	add(title)
	if unbranded := stripReleaseBrandPrefix(title); unbranded != "" {
		add(unbranded)
	}
	if stripped := stripFlattenedAnimeReleaseGroupPrefix(title); stripped != "" {
		add(stripped)
	}
	normalized := normalizeFormulaOneTitle(title)
	switch normalized {
	case "formula 1":
		add("F1")
		add("Formula")
	case "f1":
		add("Formula 1")
		add("F1")
	}
	return variants
}

func stripReleaseBrandPrefix(title string) string {
	normalized := normalizeForContainment(title)
	for _, prefix := range []string{"dc showcase shorts ", "dc showcase "} {
		if remainder, ok := strings.CutPrefix(normalized, prefix); ok {
			return strings.TrimSpace(remainder)
		}
	}
	return ""
}

func stripFlattenedAnimeReleaseGroupPrefix(title string) string {
	normalized := normalizeForContainment(title)
	for _, prefix := range flattenedAnimeReleaseGroupPrefixes {
		if remainder, ok := strings.CutPrefix(normalized, prefix+" "); ok {
			return strings.TrimSpace(remainder)
		}
	}
	return ""
}

func formulaOneEventMatchesTarget(title string, targetSeason, targetEpisode int) bool {
	if targetSeason <= 0 || targetEpisode <= 0 {
		return false
	}
	year, eventNumbers, ok := parseFormulaOneEvents(title)
	return ok && year == targetSeason && intSliceContains(eventNumbers, targetEpisode)
}

func parseFormulaOneEvents(title string) (int, []int, bool) {
	xYear, xNumber, xRaw, hasX := parseFormulaOneEventPattern(formulaOneXPattern, title)
	roundYear, roundNumber, _, hasRound := parseFormulaOneEventPattern(formulaOneRoundPattern, title)

	if hasX {
		// Torrentio uses both "2026x14 R01" (TVDB episode 14, round 1)
		// and "2026x004 R01" (release sequence 004, round 1). Treat
		// three-digit x values as sequence numbers when a round is present.
		if len(xRaw) <= 2 || !hasRound || roundYear != xYear {
			return xYear, []int{xNumber}, true
		}
		return roundYear, []int{roundNumber}, true
	}

	if hasRound {
		return roundYear, []int{roundNumber}, true
	}

	return 0, nil, false
}

func parseFormulaOneEventPattern(pattern *regexp.Regexp, title string) (int, int, string, bool) {
	matches := pattern.FindStringSubmatch(title)
	if len(matches) != 3 {
		return 0, 0, "", false
	}
	year, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0, 0, "", false
	}
	eventNumber, err := strconv.Atoi(matches[2])
	if err != nil {
		return 0, 0, "", false
	}
	return year, eventNumber, matches[2], true
}

func intSliceContains(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func normalizeFormulaOneTitle(title string) string {
	normalized := normalizeForContainment(title)
	fields := strings.Fields(normalized)
	for len(fields) > 0 {
		if _, err := strconv.Atoi(fields[0]); err == nil {
			fields = fields[1:]
			continue
		}
		break
	}
	if len(fields) == 1 && fields[0] == "f1" {
		return "f1"
	}
	if len(fields) == 1 && fields[0] == "formula1" {
		return "formula 1"
	}
	if len(fields) == 2 && fields[0] == "formula" && fields[1] == "1" {
		return "formula 1"
	}
	return normalized
}

func formulaOneTitleIdentity(normalizedTitle string) string {
	fields := strings.Fields(normalizedTitle)
	for i, field := range fields {
		if field == "f1" {
			return "f1"
		}
		if field == "formula1" {
			return "formula 1"
		}
		if field == "formula" && i+1 < len(fields) && fields[i+1] == "1" {
			return "formula 1"
		}
	}
	return ""
}

func formulaOneEventTerms(title string) []string {
	normalized := normalizeForContainment(title)
	if formulaOneTitleIdentity(normalized) == "" {
		return nil
	}
	terms := []string{}
	add := func(term string) {
		if strings.Contains(normalized, term) {
			terms = append(terms, term)
		}
	}
	add("bahrain")
	add("barcelona")
	add("pre season")
	add("testing")
	add("shakedown")
	add("qualifying")
	add("sprint")
	add("race")
	return terms
}

func formulaOneEventTermsMatch(title string, expectedTerms []string) bool {
	normalized := normalizeForContainment(title)
	for _, term := range expectedTerms {
		if !strings.Contains(normalized, term) {
			return false
		}
	}
	return true
}

// normalizeForContainment normalizes a title for containment comparison.
// Converts to lowercase, replaces separators with spaces, and collapses whitespace.
func normalizeApostropheAsSpace(s string) string {
	return normalizeForContainment(strings.NewReplacer("'", " ", "’", " ", "‘", " ", "ʼ", " ", "`", " ").Replace(html.UnescapeString(s)))
}

func normalizeForContainment(s string) string {
	s = html.UnescapeString(s)
	s = strings.ToLower(s)
	s = strings.NewReplacer(
		"'", "",
		"`", "",
		"’", "",
		"‘", "",
		"ʼ", "",
	).Replace(s)
	// Replace common separators with spaces
	s = strings.ReplaceAll(s, ".", " ")
	s = strings.ReplaceAll(s, "-", " ")
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.ReplaceAll(s, ":", " ")
	s = strings.ReplaceAll(s, "(", " ")
	s = strings.ReplaceAll(s, ")", " ")
	s = strings.ReplaceAll(s, "[", " ")
	s = strings.ReplaceAll(s, "]", " ")
	s = strings.ReplaceAll(s, "{", " ")
	s = strings.ReplaceAll(s, "}", " ")
	// Strip diacritical marks (é→e, ü→u, etc.)
	s = stripDiacritics(s)
	// Collapse multiple spaces and trim
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

// stripDiacritics removes combining marks from a string after NFD decomposition,
// converting accented characters to their base form (e.g., "réseau" → "reseau").
func stripDiacritics(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// titleContainmentScore returns a similarity score based on containment between
// a parsed result title (title1) and a candidate/expected title (title2).
//
// Direction matters to avoid false positives from spinoff shows:
//   - candidate contains parsed (result is subset of expected): always valid
//     e.g., expected "The Matrix Reloaded" contains result "Matrix Reloaded"
//   - parsed contains candidate (result has MORE words than expected): only valid
//     if the candidate appears at the START of the parsed title (prefix match)
//     e.g., expected "F1" at start of result "F1 The Movie" → OK
//     e.g., expected "The First 48" NOT at start of "After the First 48" → rejected
func titleContainmentScore(parsedTitle, candidate string) float64 {
	// Require minimum length to avoid matching single characters
	if len(candidate) < 2 || len(parsedTitle) < 2 {
		return 0
	}

	// Case 1: candidate (expected) is longer or equal and contains the parsed title.
	// This means the result is a subset of the expected title. Only treat it as a
	// high-confidence match when the subset is substantial; otherwise a generic
	// trailing word can match a different show (e.g. "Ragnarok" vs "Record of Ragnarok").
	if len(candidate) >= len(parsedTitle) && strings.Contains(candidate, parsedTitle) {
		return candidateContainsParsedScore(candidate, parsedTitle)
	}

	// Case 2: parsed title (result) is longer and contains the candidate
	// Only valid if the candidate appears at the START (prefix match)
	// This prevents "After the First 48" from matching "The First 48"
	// but allows "F1 The Movie" to match "F1"
	if len(parsedTitle) > len(candidate) && strings.HasPrefix(parsedTitle, candidate) {
		// Verify word boundary at end of prefix
		endIdx := len(candidate)
		if endIdx == len(parsedTitle) || parsedTitle[endIdx] == ' ' {
			candidateWords := strings.Fields(candidate)
			parsedWords := strings.Fields(parsedTitle)
			if len(candidateWords) == 1 && len(parsedWords) > 1 && !containsDigit(candidateWords[0]) {
				return 0
			}
			ratio := float64(len(candidate)) / float64(len(parsedTitle))
			if len(candidate) <= 3 && ratio < 0.2 {
				return 0.92
			}
			return 0.90 + (ratio * 0.10)
		}
	}

	return 0
}

func isSeriesPrefixExtensionMismatch(parsedTitle, matchedTitle string, allowAnimeSeasonSubtitle bool) bool {
	parsed := normalizeForContainment(parsedTitle)
	expected := normalizeForContainment(matchedTitle)
	if parsed == "" || expected == "" || parsed == expected {
		return false
	}
	if !strings.HasPrefix(parsed, expected) {
		return false
	}
	endIdx := len(expected)
	if endIdx >= len(parsed) || parsed[endIdx] != ' ' {
		return false
	}
	if formulaOneTitleIdentity(expected) != "" {
		return false
	}
	extraWords := strings.Fields(strings.TrimSpace(parsed[endIdx:]))
	if allowAnimeSeasonSubtitle {
		// Anime releases commonly append a multi-word season title while keeping
		// the base series title (for example, "Dr Stone New World"). Preserve
		// that established matching behavior, but continue rejecting ambiguous
		// one-word extensions such as a distinct sequel or spinoff name.
		return len(extraWords) == 1
	}
	// For ordinary series, an unmatched suffix of any length can identify a
	// separate show. The release year is frequently omitted, so title identity
	// must reject these before a same-numbered episode can be selected.
	return len(extraWords) > 0
}

// trailingAbsoluteEpisode recovers anime release names that ptt-go leaves in
// the parsed title, for example "Kidou Senkan Nadesico-01". The suffix must be
// the only content after the matched title so years and arbitrary title text
// are not reinterpreted as episodes.
func trailingAbsoluteEpisode(parsedTitle, matchedTitle string) (int, bool) {
	parsed := normalizeForContainment(parsedTitle)
	expected := normalizeForContainment(matchedTitle)
	if parsed == "" || expected == "" || !strings.HasPrefix(parsed, expected) {
		return 0, false
	}
	remainder := strings.TrimSpace(strings.TrimPrefix(parsed, expected))
	if !absoluteSuffixPattern.MatchString(remainder) {
		return 0, false
	}
	episode, err := strconv.Atoi(remainder)
	if err != nil || episode <= 0 {
		return 0, false
	}
	return episode, true
}

// hasEpisodeSideContentMarker identifies release suffixes that describe
// ancillary anime content rather than a regular numbered episode. It is only
// used for normal seasons; season-zero searches may legitimately target OVAs.
func hasEpisodeSideContentMarker(rawTitle, matchedTitle string) bool {
	suffix, ok := normalizedTitleSuffix(rawTitle, matchedTitle)
	if !ok || suffix == "" {
		return false
	}
	fields := strings.Fields(suffix)
	tokens := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		tokens[field] = struct{}{}
	}
	has := func(token string) bool {
		_, found := tokens[token]
		return found
	}

	for _, marker := range []string{"movie", "film", "ova", "oav", "trailer", "soundtrack", "ost", "ncop", "nced", "creditless"} {
		if has(marker) {
			return true
		}
	}
	return strings.Contains(" "+suffix+" ", " motion picture ") ||
		strings.Contains(" "+suffix+" ", " music cd ") ||
		(has("op") && has("ed"))
}

func normalizedTitleSuffix(rawTitle, matchedTitle string) (string, bool) {
	raw := normalizeForContainment(rawTitle)
	expected := normalizeForContainment(matchedTitle)
	if raw == "" || expected == "" {
		return "", false
	}
	start := strings.Index(raw, expected)
	if start < 0 {
		return "", false
	}
	if start > 0 && raw[start-1] != ' ' {
		return "", false
	}
	end := start + len(expected)
	if end < len(raw) && raw[end] != ' ' {
		return "", false
	}
	return strings.TrimSpace(raw[end:]), true
}

// isPlausibleEpisodeLessPack keeps exact-title releases and explicitly marked
// batches. Those frequently contain the requested episode even when the
// indexer title has no episode range. Title extensions without a pack marker
// are too ambiguous and commonly represent sequels, movies, or OVAs.
func isPlausibleEpisodeLessPack(rawTitle, parsedTitle, matchedTitle string) bool {
	if normalizeForContainment(parsedTitle) == normalizeForContainment(matchedTitle) {
		return true
	}
	normalizedRaw := normalizeForContainment(rawTitle)
	for _, field := range strings.Fields(normalizedRaw) {
		if field == "batch" || field == "complete" {
			return true
		}
	}
	return false
}

func isStrongTitleIdentity(parsedTitle, matchedTitle string, titleSimilarity float64) bool {
	parsed := normalizeForContainment(parsedTitle)
	expected := normalizeForContainment(matchedTitle)
	if parsed == "" || expected == "" {
		return false
	}
	if parsed == expected {
		return true
	}
	if stripLeadingTitleArticle(parsed) == stripLeadingTitleArticle(expected) {
		return true
	}
	// Release names turn an elided apostrophe into a separator
	// ("Harry.Potter.a.l.ecole.des.sorciers" for "à l'école"), while
	// normalizeForContainment deletes it ("lecole"). Compare with the
	// apostrophe read as a space too.
	if p, e := normalizeApostropheAsSpace(parsedTitle), normalizeApostropheAsSpace(matchedTitle); p != "" &&
		stripLeadingTitleArticle(p) == stripLeadingTitleArticle(e) {
		return true
	}
	// Catalog names such as "Treasure Island (2026)" carry a disambiguating
	// year that release parsers strip from the release title. The year itself
	// is verified separately, so compare the names without it. Only the catalog
	// side is stripped: a year in the release title ("Godzilla 2000",
	// "Blade Runner 2049") is part of that release's name.
	if e := stripTrailingTitleYear(expected); e != "" && e != expected &&
		stripLeadingTitleArticle(parsed) == stripLeadingTitleArticle(e) {
		return true
	}
	if formulaOneTitleIdentity(parsed) != "" && formulaOneTitleIdentity(parsed) == formulaOneTitleIdentity(expected) {
		return true
	}
	if hasInsertedSequelNumber(parsed, expected) {
		return true
	}
	return titleSimilarity >= 0.99
}

// hasInsertedSequelNumber reports whether parsed is expected with a sequel
// number inserted inside it, as release names of film series do
// ("Harry Potter 5 und der Orden des Phoenix" for "Harry Potter und der
// Orden des Phoenix"). A trailing number ("Rocky 2") names a different film
// and does not count. Both titles are normalized.
func hasInsertedSequelNumber(parsed, expected string) bool {
	fields := strings.Fields(parsed)
	expectedFields := strings.Fields(expected)
	if len(fields) != len(expectedFields)+1 {
		return false
	}
	for i := 1; i < len(fields)-1; i++ {
		if len(fields[i]) > 2 || !containsOnlyDigits(fields[i]) || slices.Contains(expectedFields, fields[i]) {
			continue
		}
		rest := strings.Join(append(append([]string(nil), fields[:i]...), fields[i+1:]...), " ")
		if rest == expected || stripLeadingTitleArticle(rest) == stripLeadingTitleArticle(expected) {
			return true
		}
	}
	return false
}

func containsOnlyDigits(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return value != ""
}

func rawTitleHasStrongIdentity(rawTitle, matchedTitle string) bool {
	for _, variant := range rawTitlePrefixVariants(rawTitle) {
		if isStrongTitleIdentity(variant, matchedTitle, similarity.Similarity(matchedTitle, variant)) {
			return true
		}
	}
	return false
}

// stripTrailingTitleYear drops a final 19xx/20xx token from a normalized title.
func stripTrailingTitleYear(title string) string {
	fields := strings.Fields(title)
	if len(fields) < 2 {
		return title
	}
	last := fields[len(fields)-1]
	if len(last) == 4 && (strings.HasPrefix(last, "19") || strings.HasPrefix(last, "20")) {
		if _, err := strconv.Atoi(last); err == nil {
			return strings.Join(fields[:len(fields)-1], " ")
		}
	}
	return title
}

func stripLeadingTitleArticle(title string) string {
	fields := strings.Fields(title)
	if len(fields) <= 1 {
		return title
	}
	switch fields[0] {
	case "the", "a", "an":
		return strings.Join(fields[1:], " ")
	default:
		return title
	}
}

func containsDigit(value string) bool {
	for _, r := range value {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func candidateContainsParsedScore(candidate, parsedTitle string) float64 {
	score := containmentScoreWithBoundaryCheck(candidate, parsedTitle)
	if score == 0 {
		return 0
	}
	if isSubstantialTitleSubset(candidate, parsedTitle) {
		return score
	}
	return 0
}

func isSubstantialTitleSubset(candidate, parsedTitle string) bool {
	if candidate == parsedTitle {
		return true
	}

	candidateWords := strings.Fields(candidate)
	parsedWords := strings.Fields(parsedTitle)
	if len(candidateWords) == 0 || len(parsedWords) == 0 {
		return false
	}

	// A single word that is only part of a longer expected title is too ambiguous.
	if len(parsedWords) == 1 && len(candidateWords) > 1 {
		return false
	}

	ratio := float64(len(parsedTitle)) / float64(len(candidate))
	return ratio >= 0.60
}

// containmentScoreWithBoundaryCheck checks word boundaries and returns a containment score.
func containmentScoreWithBoundaryCheck(longer, shorter string) float64 {
	idx := strings.Index(longer, shorter)
	if idx == -1 {
		return 0
	}

	// Check start boundary
	validStart := idx == 0 || longer[idx-1] == ' '
	// Check end boundary
	endIdx := idx + len(shorter)
	validEnd := endIdx == len(longer) || longer[endIdx] == ' '

	if !validStart || !validEnd {
		return 0
	}

	ratio := float64(len(shorter)) / float64(len(longer))

	if len(shorter) <= 3 && ratio < 0.2 {
		return 0.92
	}

	return 0.90 + (ratio * 0.10)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// getPackEpisodeCount gets the number of episodes in a pack using the resolver.
// Priority: 1) Use resolver for accurate count, 2) Use legacy totalSeriesEpisodes,
// 3) Estimate from seasons array, 4) Return 0 if no information available.
const defaultEpisodesPerSeason = 13 // Fallback estimate for most TV shows

func getPackEpisodeCount(seasons []int, isCompletePack bool, resolver EpisodeCountResolver, legacyTotal int) int {
	// Priority 1: Use resolver for accurate metadata-based counts
	if resolver != nil {
		if isCompletePack && len(seasons) == 0 {
			// Complete pack with no season info - get total series episodes
			if total := resolver.GetTotalSeriesEpisodes(); total > 0 {
				return total
			}
		} else if len(seasons) > 0 {
			// Pack with specific seasons - get episodes for those seasons
			if count := resolver.GetEpisodesForSeasons(seasons); count > 0 {
				return count
			}
		}
	}

	// Priority 2: Use legacy total if provided (backwards compatibility)
	if legacyTotal > 0 {
		return legacyTotal
	}

	// Priority 3: Estimate from seasons array
	if len(seasons) > 0 {
		return len(seasons) * defaultEpisodesPerSeason
	}

	// No information available - return 0 to signal unknown
	return 0
}

// Deprecated: use getPackEpisodeCount instead
func estimatePackEpisodeCount(seasons []int, totalSeriesEpisodes int) int {
	return getPackEpisodeCount(seasons, len(seasons) == 0, nil, totalSeriesEpisodes)
}

// minUnverifiedPackEpisodes is the smallest episode range accepted as a season
// pack when metadata cannot confirm the season's episode count.
const minUnverifiedPackEpisodes = 3

// shouldRejectNonSeasonPack rejects releases that cannot supply a whole season:
// single episodes, dated daily episodes, and episode ranges that do not cover
// the target season. Episode-less season/complete packs pass; their season was
// already validated by shouldRejectByTargetEpisode.
func shouldRejectNonSeasonPack(parsed *parsett.ParsedTitle, isCompletePack, hasDailyDate bool, opts Options) (bool, string) {
	if parsed == nil {
		return false, ""
	}
	if hasDailyDate {
		return true, "dated episode release is not a season pack"
	}
	if isCompletePack || len(parsed.Episodes) == 0 {
		return false, ""
	}
	if len(parsed.Episodes) == 1 {
		return true, fmt.Sprintf("single episode E%02d is not a season pack", parsed.Episodes[0])
	}

	minEp, maxEp := parsed.Episodes[0], parsed.Episodes[0]
	for _, ep := range parsed.Episodes {
		if ep < minEp {
			minEp = ep
		}
		if ep > maxEp {
			maxEp = ep
		}
	}
	expected := 0
	if opts.EpisodeResolver != nil && opts.TargetSeason > 0 {
		expected = opts.EpisodeResolver.GetEpisodesForSeasons([]int{opts.TargetSeason})
	}
	if expected > 0 {
		if minEp <= 1 && maxEp >= expected {
			return false, ""
		}
		return true, fmt.Sprintf("episode range E%02d-E%02d does not cover the %d-episode season", minEp, maxEp, expected)
	}
	if minEp <= 1 && len(parsed.Episodes) >= minUnverifiedPackEpisodes {
		return false, ""
	}
	return true, fmt.Sprintf("episode range E%02d-E%02d is not a season pack", minEp, maxEp)
}

// shouldRejectByTargetEpisode checks if a result should be rejected based on target episode info.
// Returns (shouldReject, reason) where reason explains why the result was rejected.
func shouldRejectByTargetEpisode(rawTitle string, parsed *parsett.ParsedTitle, opts Options) (bool, string) {
	if parsed == nil {
		return false, ""
	}
	hasTargetSeason := opts.TargetSeason > 0 || (opts.TargetSeason == 0 && opts.TargetEpisode > 0)

	// Case 1: Season pack(s) - reject if none of the seasons match the target
	// A season pack has seasons but no specific episodes
	isSeasonPack := len(parsed.Seasons) > 0 && len(parsed.Episodes) == 0

	if isSeasonPack && hasTargetSeason {
		// Check if target season is in the pack's seasons
		targetInPack := false
		for _, s := range parsed.Seasons {
			if s == opts.TargetSeason {
				targetInPack = true
				break
			}
		}
		if !targetInPack {
			return true, fmt.Sprintf("season pack contains seasons %v but target is S%02d", parsed.Seasons, opts.TargetSeason)
		}
	}

	// Case 2: Single episode or episode range - check season and episode match
	// This handles S01E01 style releases and fansub absolute releases
	hasEpisodes := len(parsed.Episodes) > 0
	hasSeason := len(parsed.Seasons) > 0

	if hasEpisodes {
		// Detect anime absolute format only for titles identified as anime. Long-running
		// non-anime series can also have high seasonal and absolute episode numbers.
		isAnimeAbsoluteFormat := false
		if opts.IsAnime && !hasSeason {
			// Fansub style: "[SubsPlease] Anime - 1153 (1080p)" - no season, just episode
			isAnimeAbsoluteFormat = true
		} else if opts.IsAnime && len(parsed.Seasons) == 1 && (parsed.Seasons[0] == 1 || opts.TargetAbsoluteEpisode > 0) {
			// SxxE#### style - check if episode number suggests absolute (> typical season length).
			// Some indexers normalize long-running anime absolute releases as S01E1161,
			// while others use the current TVDB season as S23E1161. Only treat these
			// as absolute when a target absolute episode is available.
			for _, ep := range parsed.Episodes {
				if ep > 100 {
					isAnimeAbsoluteFormat = true
					break
				}
			}
		}

		if isAnimeAbsoluteFormat && opts.TargetAbsoluteEpisode > 0 {
			// For anime absolute format, check if any episode matches the target absolute
			hasMatchingEpisode := false
			for _, ep := range parsed.Episodes {
				if ep == opts.TargetAbsoluteEpisode {
					hasMatchingEpisode = true
					break
				}
			}
			if !hasMatchingEpisode {
				// Check if it's a range that includes the target
				if len(parsed.Episodes) > 1 {
					minEp, maxEp := parsed.Episodes[0], parsed.Episodes[0]
					for _, ep := range parsed.Episodes {
						if ep < minEp {
							minEp = ep
						}
						if ep > maxEp {
							maxEp = ep
						}
					}
					if opts.TargetAbsoluteEpisode >= minEp && opts.TargetAbsoluteEpisode <= maxEp {
						hasMatchingEpisode = true
					}
				}
			}
			if !hasMatchingEpisode {
				return true, fmt.Sprintf("anime episode %v does not match target absolute episode %d", parsed.Episodes, opts.TargetAbsoluteEpisode)
			}
		} else if !isAnimeAbsoluteFormat && hasSeason && hasTargetSeason {
			// Standard seasonal release - check season then episode
			seasonMatch := false
			for _, s := range parsed.Seasons {
				if s == opts.TargetSeason {
					seasonMatch = true
					break
				}
			}
			if !seasonMatch {
				return true, fmt.Sprintf("episode is from season(s) %v but target is S%02d", parsed.Seasons, opts.TargetSeason)
			}
			// Also reject if the result has a specific episode that doesn't match the target.
			// Skip only when parsett has double-parsed a season-only title as an episode
			// (e.g. "[SubsPlease] One Piece - Season 22 [1080p]" → Seasons=[22], Episodes=[22]).
			// An explicit S67E067 title also has equal season/episode values and must still
			// be checked against the requested episode.
			if opts.TargetEpisode > 0 {
				episodeIsSeason := len(parsed.Episodes) == 1 && len(parsed.Seasons) == 1 &&
					parsed.Episodes[0] == parsed.Seasons[0] && !explicitEpisodePattern.MatchString(rawTitle)
				if !episodeIsSeason && !episodeMatchesTarget(parsed.Episodes, opts.TargetEpisode) {
					return true, fmt.Sprintf("episode %v does not match target S%02dE%02d", parsed.Episodes, opts.TargetSeason, opts.TargetEpisode)
				}
			}
		} else if isAnimeAbsoluteFormat && opts.TargetAbsoluteEpisode == 0 && opts.TargetEpisode > 0 && hasSeason {
			// High episode number on S01 but not an anime title (TargetAbsoluteEpisode not set).
			// e.g. Antigang S01E112 when we want S01E111 — still need season+episode checks.
			if opts.TargetSeason > 0 {
				seasonMatch := false
				for _, s := range parsed.Seasons {
					if s == opts.TargetSeason {
						seasonMatch = true
						break
					}
				}
				if !seasonMatch {
					return true, fmt.Sprintf("episode is from season(s) %v but target is S%02d", parsed.Seasons, opts.TargetSeason)
				}
			}
			if !episodeMatchesTarget(parsed.Episodes, opts.TargetEpisode) {
				return true, fmt.Sprintf("episode %v does not match target S%02dE%02d", parsed.Episodes, opts.TargetSeason, opts.TargetEpisode)
			}
		}
	}

	// Case 3: Absolute episode filtering for season packs
	// If we have a target absolute episode and an episode resolver, we can check
	// if a season pack could possibly contain the target absolute episode
	if opts.TargetAbsoluteEpisode > 0 && opts.EpisodeResolver != nil && isSeasonPack {
		// Calculate the absolute episode range for the seasons in this pack
		minAbsolute, maxAbsolute := getAbsoluteEpisodeRange(parsed.Seasons, opts.EpisodeResolver)

		if maxAbsolute > 0 && opts.TargetAbsoluteEpisode > maxAbsolute {
			return true, fmt.Sprintf("season pack (seasons %v) contains absolute episodes %d-%d but target is absolute %d",
				parsed.Seasons, minAbsolute, maxAbsolute, opts.TargetAbsoluteEpisode)
		}
		if minAbsolute > 0 && opts.TargetAbsoluteEpisode < minAbsolute {
			return true, fmt.Sprintf("season pack (seasons %v) contains absolute episodes %d-%d but target is absolute %d",
				parsed.Seasons, minAbsolute, maxAbsolute, opts.TargetAbsoluteEpisode)
		}
	}

	return false, ""
}

// episodeMatchesTarget checks whether the target episode is present in episodes
// (exact match) or falls within the range when there are multiple episodes (multi-ep file).
func episodeMatchesTarget(episodes []int, target int) bool {
	for _, ep := range episodes {
		if ep == target {
			return true
		}
	}
	if len(episodes) > 1 {
		minEp, maxEp := episodes[0], episodes[0]
		for _, ep := range episodes {
			if ep < minEp {
				minEp = ep
			}
			if ep > maxEp {
				maxEp = ep
			}
		}
		if target >= minEp && target <= maxEp {
			return true
		}
	}
	return false
}

// getAbsoluteEpisodeRange calculates the absolute episode range for given seasons.
// Returns (minAbsolute, maxAbsolute). Returns (0, 0) if calculation is not possible.
func getAbsoluteEpisodeRange(seasons []int, resolver EpisodeCountResolver) (int, int) {
	if resolver == nil || len(seasons) == 0 {
		return 0, 0
	}

	// We need the episode resolver to be a SeriesEpisodeResolver to access per-season counts
	ser, ok := resolver.(*SeriesEpisodeResolver)
	if !ok || ser == nil || ser.SeasonEpisodeCounts == nil {
		return 0, 0
	}

	// Find min and max season in the pack
	minSeason, maxSeason := seasons[0], seasons[0]
	for _, s := range seasons {
		if s < minSeason {
			minSeason = s
		}
		if s > maxSeason {
			maxSeason = s
		}
	}

	// Calculate absolute episode numbers
	// minAbsolute = sum of episodes in seasons 1 to (minSeason-1) + 1
	// maxAbsolute = sum of episodes in seasons 1 to maxSeason
	minAbsolute := 1
	for s := 1; s < minSeason; s++ {
		if count, ok := ser.SeasonEpisodeCounts[s]; ok {
			minAbsolute += count
		}
	}

	maxAbsolute := 0
	for s := 1; s <= maxSeason; s++ {
		if count, ok := ser.SeasonEpisodeCounts[s]; ok {
			maxAbsolute += count
		}
	}

	return minAbsolute, maxAbsolute
}
