package filter

import (
	"log"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/utils/parsett"
)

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
	rejectOversize := func(result models.NZBResult, reason string) {
		detailed = append(detailed, FilteredResult{Result: result, Passed: false, RejectReason: reason, SizeExceeded: true})
	}
	accept := func(result models.NZBResult) {
		detailed = append(detailed, FilteredResult{Result: result, Passed: true})
	}

	for i, result := range results {
		filterOneResult(i, result, opts, candidateTitles, parsedMap, compiledRequiredTerms, compiledFilterOutTerms, expectedFormulaOneTerms, reject, rejectOversize, accept)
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

// filterOneResult applies the filters of ResultsWithDetails to one result.
func filterOneResult(i int, result models.NZBResult, opts Options, candidateTitles []string, parsedMap map[string]*parsett.ParsedTitle, compiledRequiredTerms []CompiledTerm, compiledFilterOutTerms []CompiledTerm, expectedFormulaOneTerms []string, reject func(result models.NZBResult, reason string), rejectOversize func(result models.NZBResult, reason string), accept func(result models.NZBResult)) {
	fp := &resultFilterPass{
		i:                       i,
		result:                  result,
		opts:                    opts,
		candidateTitles:         candidateTitles,
		parsedMap:               parsedMap,
		compiledRequiredTerms:   compiledRequiredTerms,
		compiledFilterOutTerms:  compiledFilterOutTerms,
		expectedFormulaOneTerms: expectedFormulaOneTerms,
		reject:                  reject,
		rejectOversize:          rejectOversize,
		accept:                  accept,
	}
	if fp.checkTermsAndParse() {
		return
	}
	if fp.checkTitleIdentity() {
		return
	}
	if fp.checkSizeAndQuality() {
		return
	}
}

// resultFilterPass carries what the phases of filterOneResult share.
type resultFilterPass struct {
	i                       int
	result                  models.NZBResult
	opts                    Options
	candidateTitles         []string
	parsedMap               map[string]*parsett.ParsedTitle
	compiledRequiredTerms   []CompiledTerm
	compiledFilterOutTerms  []CompiledTerm
	expectedFormulaOneTerms []string
	reject                  func(result models.NZBResult, reason string)
	rejectOversize          func(result models.NZBResult, reason string)
	accept                  func(result models.NZBResult)
	skipNameFiltering       bool
	hasDailyDate            bool
	parsed                  *parsett.ParsedTitle
	isCompletePack          bool
	episodeOpts             Options
}
