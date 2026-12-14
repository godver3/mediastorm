package indexer

import (
	"log"
	"sort"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/models"
	"novastream/utils/filter"
	"novastream/utils/language"
)

// Comparison functions return -1 if i wins, 0 if tie, 1 if j wins.

func compareServicePriority(i, j models.NZBResult, priority config.StreamingServicePriority) int {
	if priority == config.StreamingServicePriorityNone {
		return 0
	}
	iIsPrioritized := (priority == config.StreamingServicePriorityUsenet && i.ServiceType == models.ServiceTypeUsenet) ||
		(priority == config.StreamingServicePriorityDebrid && i.ServiceType == models.ServiceTypeDebrid)
	jIsPrioritized := (priority == config.StreamingServicePriorityUsenet && j.ServiceType == models.ServiceTypeUsenet) ||
		(priority == config.StreamingServicePriorityDebrid && j.ServiceType == models.ServiceTypeDebrid)

	if iIsPrioritized && !jIsPrioritized {
		return -1
	}
	if !iIsPrioritized && jIsPrioritized {
		return 1
	}
	return 0
}

func compareResolution(i, j models.NZBResult) int {
	resI := extractResolutionFromResult(i)
	resJ := extractResolutionFromResult(j)
	if resI > resJ {
		return -1
	}
	if resI < resJ {
		return 1
	}
	return 0
}

func compareLanguage(i, j models.NZBResult, preferredLang string) int {
	if preferredLang == "" {
		return 0
	}
	iHas := language.HasPreferredLanguage(i.Attributes["languages"], preferredLang)
	jHas := language.HasPreferredLanguage(j.Attributes["languages"], preferredLang)
	if iHas && !jHas {
		return -1
	}
	if !iHas && jHas {
		return 1
	}
	return 0
}

func compareSize(i, j models.NZBResult) int {
	iSize := i.EffectiveItemSizeBytes()
	jSize := j.EffectiveItemSizeBytes()
	if iSize > jSize {
		return -1
	}
	if iSize < jSize {
		return 1
	}
	return 0
}

func comparePreferredScraper(i, j models.NZBResult, preferredScraper string) int {
	if preferredScraper == "" {
		return 0
	}
	iMatch := strings.EqualFold(i.Indexer, preferredScraper)
	jMatch := strings.EqualFold(j.Indexer, preferredScraper)
	if iMatch && !jMatch {
		return -1
	}
	if !iMatch && jMatch {
		return 1
	}
	return 0
}

// compareEpisodeYearMatch gives targeted episode results matching the series
// year precedence only when another passed result has a conflicting year.
func compareEpisodeYearMatch(i, j models.NZBResult) int {
	iMatch := i.Attributes["episodeYearPriority"] == "true"
	jMatch := j.Attributes["episodeYearPriority"] == "true"
	if iMatch && !jMatch {
		return -1
	}
	if !iMatch && jMatch {
		return 1
	}
	return 0
}

func episodeYearWithinTolerance(candidate, expected int) bool {
	if candidate <= 0 || expected <= 0 {
		return false
	}
	difference := candidate - expected
	if difference < 0 {
		difference = -difference
	}
	return difference <= filter.MaxYearDifference
}

// applyEpisodeYearPriority activates series-year precedence only when an
// explicit, conflicting year remains in the passed result set. A target
// episode's air year, season premiere year, and verified mapped identity year
// are valid and must not be treated as reboot conflicts.
func applyEpisodeYearPriority(results []models.NZBResult, seriesYear, episodeAirYear int) {
	applyEpisodeYearPriorityFor(results, seriesYear, episodeAirYear, false)
}

// applyEpisodeYearPriorityFor is applyEpisodeYearPriority for a series whose
// name another series of another year shares (nameShared, see
// title_collision.go). Then releases without a year are as suspect as ones
// with a conflicting year: they are how the older series is named. Releases
// naming a valid year (the series, season, air or mapped year) take precedence.
func applyEpisodeYearPriorityFor(results []models.NZBResult, seriesYear, episodeAirYear int, nameShared bool) {
	for i := range results {
		delete(results[i].Attributes, "episodeYearPriority")
	}
	if seriesYear <= 0 {
		return
	}

	hasConflict := false
	for _, result := range results {
		if result.Attributes["episodeSeasonYearMatch"] == "true" || result.Attributes["episodeMappedYearMatch"] == "true" {
			continue
		}
		releaseYear, err := strconv.Atoi(result.Attributes["episodeReleaseYear"])
		if err != nil || releaseYear <= 0 {
			continue
		}
		if episodeYearWithinTolerance(releaseYear, seriesYear) || episodeYearWithinTolerance(releaseYear, episodeAirYear) {
			continue
		}
		hasConflict = true
		break
	}
	if nameShared {
		for i := range results {
			a := results[i].Attributes
			if a["episodeYearMatch"] == "true" || a["episodeSeasonYearMatch"] == "true" || a["episodeMappedYearMatch"] == "true" || a["episodeAirYearMatch"] == "true" {
				a["episodeYearPriority"] = "true"
			}
		}
		return
	}
	if !hasConflict {
		return
	}

	for i := range results {
		if results[i].Attributes["episodeYearMatch"] == "true" {
			results[i].Attributes["episodeYearPriority"] = "true"
		}
	}
}

func compareDeterministicTieBreaker(i, j models.NZBResult) int {
	valuesI := []string{
		strings.ToLower(strings.TrimSpace(i.Title)),
		strings.ToLower(strings.TrimSpace(string(i.ServiceType))),
		strings.ToLower(strings.TrimSpace(i.Indexer)),
		strings.ToLower(strings.TrimSpace(i.GUID)),
	}
	valuesJ := []string{
		strings.ToLower(strings.TrimSpace(j.Title)),
		strings.ToLower(strings.TrimSpace(string(j.ServiceType))),
		strings.ToLower(strings.TrimSpace(j.Indexer)),
		strings.ToLower(strings.TrimSpace(j.GUID)),
	}
	for idx := range valuesI {
		if valuesI[idx] < valuesJ[idx] {
			return -1
		}
		if valuesI[idx] > valuesJ[idx] {
			return 1
		}
	}
	return 0
}

func compareCountryMatch(i, j models.NZBResult) int {
	if i.Attributes["countryMatch"] != j.Attributes["countryMatch"] {
		if i.Attributes["countryMatch"] == "true" {
			return -1
		}
		return 1
	}
	return 0
}

func compareByRankingCriteria(i, j models.NZBResult, scoringCtx ScoringContext) int {
	if cmp := compareLanguage(i, j, scoringCtx.ExplicitAudioLanguage); cmp != 0 {
		return cmp
	}
	if cmp := compareCountryMatch(i, j); cmp != 0 {
		return cmp
	}
	if cmp := compareEpisodeYearMatch(i, j); cmp != 0 {
		return cmp
	}

	if scoringCtx.UseDownloadRanking {
		if cmp := compareWeights(scoringCtx.termWeight(i.Title, termDownload), scoringCtx.termWeight(j.Title, termDownload)); cmp != 0 {
			return cmp
		}
	}

	for _, criterion := range scoringCtx.RankingCriteria {
		if !criterion.Enabled {
			continue
		}

		def, ok := rankingRegistry[criterion.ID]
		if !ok {
			continue
		}
		if cmp := def.compare(i, j, scoringCtx); cmp != 0 {
			return cmp
		}
	}

	return compareDeterministicTieBreaker(i, j)
}

type rankedServiceGroup struct {
	indices  []int
	criteria []config.RankingCriterion
	position int
}

// rankingOrderByBundle first ranks each service independently with its own
// criteria, then merges the ordered service lists using the shared criteria.
// This preserves the meaning of each service-specific order while allowing the
// overall ranking (especially Service Priority) to control how services interleave.
func rankingOrderByBundle(results []models.NZBResult, baseCtx ScoringContext, rankings effectiveRankingBundle) []int {
	groups := []*rankedServiceGroup{
		{criteria: rankings.Debrid},
		{criteria: rankings.Usenet},
		{criteria: rankings.Default},
	}
	for i := range results {
		switch results[i].ServiceType {
		case models.ServiceTypeDebrid:
			groups[0].indices = append(groups[0].indices, i)
		case models.ServiceTypeUsenet:
			groups[1].indices = append(groups[1].indices, i)
		default:
			groups[2].indices = append(groups[2].indices, i)
		}
	}

	for _, group := range groups {
		ctx := baseCtx
		ctx.RankingCriteria = group.criteria
		sort.SliceStable(group.indices, func(i, j int) bool {
			return compareByRankingCriteria(results[group.indices[i]], results[group.indices[j]], ctx) < 0
		})
	}

	overallCtx := baseCtx
	overallCtx.RankingCriteria = rankings.Default
	order := make([]int, 0, len(results))
	for len(order) < len(results) {
		bestGroup := -1
		for groupIndex, group := range groups {
			if group.position >= len(group.indices) {
				continue
			}
			if bestGroup == -1 {
				bestGroup = groupIndex
				continue
			}
			candidate := results[group.indices[group.position]]
			best := groups[bestGroup]
			bestResult := results[best.indices[best.position]]
			if compareByRankingCriteria(candidate, bestResult, overallCtx) < 0 {
				bestGroup = groupIndex
			}
		}
		if bestGroup == -1 {
			break
		}
		best := groups[bestGroup]
		order = append(order, best.indices[best.position])
		best.position++
	}
	return order
}

func sortResultsByRankingBundle(results []models.NZBResult, baseCtx ScoringContext, rankings effectiveRankingBundle) {
	if len(results) < 2 {
		return
	}
	original := append([]models.NZBResult(nil), results...)
	for position, originalIndex := range rankingOrderByBundle(original, baseCtx, rankings) {
		results[position] = original[originalIndex]
	}
}

func sortScoredResultsByRankingBundle(results []models.ScoredNZBResult, baseCtx ScoringContext, rankings effectiveRankingBundle) {
	if len(results) < 2 {
		return
	}
	plain := make([]models.NZBResult, len(results))
	for i := range results {
		plain[i] = results[i].NZBResult
	}
	original := append([]models.ScoredNZBResult(nil), results...)
	for position, originalIndex := range rankingOrderByBundle(plain, baseCtx, rankings) {
		results[position] = original[originalIndex]
	}
}

// sortResultsNewestReleaseFirst is the final ordering override for release-age
// ranking. Results without a source-supplied timestamp stay behind dated
// results, retaining their existing deterministic order.
func sortResultsNewestReleaseFirst(results []models.NZBResult, preferred ...string) {
	if len(preferred) > 0 {
		defer prioritizeExplicitAudio(results, preferred[0])
	}
	sort.SliceStable(results, func(i, j int) bool {
		if cmp := compareCountryMatch(results[i], results[j]); cmp != 0 {
			return cmp < 0
		}
		iMissing := results[i].PublishDate.IsZero()
		jMissing := results[j].PublishDate.IsZero()
		if iMissing != jMissing {
			return !iMissing
		}
		if iMissing {
			return false
		}
		return results[i].PublishDate.After(results[j].PublishDate)
	})
}

func sortScoredResultsNewestReleaseFirst(results []models.ScoredNZBResult, preferred ...string) {
	if len(preferred) > 0 {
		defer prioritizeExplicitAudioScored(results, preferred[0])
	}
	sort.SliceStable(results, func(i, j int) bool {
		if cmp := compareCountryMatch(results[i].NZBResult, results[j].NZBResult); cmp != 0 {
			return cmp < 0
		}
		iMissing := results[i].PublishDate.IsZero()
		jMissing := results[j].PublishDate.IsZero()
		if iMissing != jMissing {
			return !iMissing
		}
		if iMissing {
			return false
		}
		return results[i].PublishDate.After(results[j].PublishDate)
	})
}

func (s *Service) buildScoringContext(opts SearchOptions, settings config.Settings, filterSettings models.FilterSettings, animeSettings models.AnimeFilteringSettings) ScoringContext {
	rankingCriteria := s.getEffectiveRankingCriteria(opts.UserID, opts.ClientID, settings)
	return s.buildScoringContextWithCriteria(opts, settings, filterSettings, animeSettings, rankingCriteria)
}

func (s *Service) buildScoringContextWithCriteria(opts SearchOptions, settings config.Settings, filterSettings models.FilterSettings, animeSettings models.AnimeFilteringSettings, rankingCriteria []config.RankingCriterion) ScoringContext {
	preferredTerms := filter.CompileTerms(filterSettings.PreferredTerms)
	nonPreferredTerms := filter.CompileTerms(filterSettings.NonPreferredTerms)

	if opts.IsAnime && models.BoolVal(animeSettings.AnimeLanguageEnabled, false) {
		langCode := ""
		if animeSettings.AnimePreferredLanguage != nil {
			langCode = *animeSettings.AnimePreferredLanguage
		}
		if langCode == "" {
			langCode = "eng"
		}
		animePref, animeNonPref, _ := filter.GetAnimeLanguageTerms(langCode)
		if len(animePref) > 0 {
			preferredTerms = append(preferredTerms, filter.CompileTerms(animePref)...)
		}
		if len(animeNonPref) > 0 {
			nonPreferredTerms = append(nonPreferredTerms, filter.CompileTerms(animeNonPref)...)
		}
		log.Printf("[indexer] Anime language preference enabled (lang=%s): injected %d preferred + %d non-preferred terms", langCode, len(animePref), len(animeNonPref))
	}

	return ScoringContext{
		RankingCriteria:        rankingCriteria,
		ServicePriority:        config.StreamingServicePriority(models.StringVal(filterSettings.ServicePriority, string(settings.Filtering.ServicePriority))),
		PreferredTerms:         preferredTerms,
		NonPreferredTerms:      nonPreferredTerms,
		DownloadPreferredTerms: filter.CompileTerms(filterSettings.DownloadPreferredTerms),
		UseDownloadRanking:     opts.UseDownloadRanking,
		PreferredLang:          s.getEffectiveAudioLanguage(opts.UserID, opts.ClientID, settings),
		ExplicitAudioLanguage:  s.explicitAudioLanguageFor(opts),
		PreferredScraper:       models.StringVal(filterSettings.PreferredScraper, settings.Filtering.PreferredScraper),
		weightCache:            newTermWeightCache(),
	}
}

func (s *Service) buildScoringContextForResult(opts SearchOptions, settings config.Settings, filters effectiveFilterBundle, rankings effectiveRankingBundle, animeSettings models.AnimeFilteringSettings, result models.NZBResult) ScoringContext {
	return s.buildScoringContextWithCriteria(opts, settings, filterBundleForService(filters, result.ServiceType), animeSettings, rankingBundleForService(rankings, result.ServiceType))
}

func rankingBundleForService(bundle effectiveRankingBundle, serviceType models.ContentServiceType) []config.RankingCriterion {
	switch serviceType {
	case models.ServiceTypeDebrid:
		return bundle.Debrid
	case models.ServiceTypeUsenet:
		return bundle.Usenet
	default:
		return bundle.Default
	}
}

func (s *Service) sortResultsByScore(results []models.NZBResult, scoringCtx ScoringContext) {
	if len(results) == 0 {
		return
	}

	sort.SliceStable(results, func(i, j int) bool {
		return compareByRankingCriteria(results[i], results[j], scoringCtx) < 0
	})
}
