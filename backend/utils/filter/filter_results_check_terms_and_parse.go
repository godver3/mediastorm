package filter

import (
	"fmt"
	"log"
	"strconv"

	"novastream/internal/mediaresolve"
	"novastream/models"
)

func (fp *resultFilterPass) checkTermsAndParse() (done bool) {
	fp.skipNameFiltering = fp.result.ServiceType == models.ServiceTypeDebrid && fp.result.Attributes[SkipNameFilteringAttribute] == "true"
	if len(fp.compiledRequiredTerms) > 0 && !MatchesAnyTerm(fp.result.Title, fp.compiledRequiredTerms) {
		reason := "missing required terms"
		log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
		fp.reject(fp.result, reason)
		return true
	}

	// Check filter out terms first (before parsing)
	if matchedTerm := MatchedTerm(fp.result.Title, fp.compiledFilterOutTerms); matchedTerm != "" {
		reason := fmt.Sprintf("matches filter-out term '%s'", matchedTerm)
		log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
		fp.reject(fp.result, reason)
		return true
	}

	// A daily release may use either a date or S##E##, but an explicit date is
	// authoritative. Never let a matching episode code rescue a release that
	// names a different broadcast date.
	fp.hasDailyDate = false
	if !fp.skipNameFiltering && fp.opts.IsDaily && fp.opts.TargetAirDate != "" {
		if year, month, day, hasExplicitDate := mediaresolve.ParseDailyDate(fp.result.Title); hasExplicitDate {
			candidateDate := fmt.Sprintf("%04d-%02d-%02d", year, month, day)
			if !mediaresolve.CandidateMatchesDailyDate(fp.result.Title, fp.opts.TargetAirDate, 0) {
				reason := fmt.Sprintf("explicit air date %s does not match target %s", candidateDate, fp.opts.TargetAirDate)
				log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
				fp.reject(fp.result, reason)
				return true
			}
			fp.hasDailyDate = true
		}
	}

	// Get the parsed result from the batch
	fp.parsed = fp.parsedMap[fp.result.Title]
	if fp.parsed == nil {
		log.Printf("[filter] Failed to parse title %q - keeping result", fp.result.Title)
		// Keep results we can't parse to avoid false negatives
		fp.accept(fp.result)
		return true
	}

	// Ensure attributes map is initialized early (needed for year match tagging)
	attributes := make(map[string]string, len(fp.result.Attributes)+8)
	for key, value := range fp.result.Attributes {
		attributes[key] = value
	}
	fp.result.Attributes = attributes
	if attributes["mappedCatalogEpisode"] != "" {
		attributes["targetSeason"] = strconv.Itoa(fp.opts.TargetSeason)
		attributes["targetEpisode"] = strconv.Itoa(fp.opts.TargetEpisode)
		attributes["targetEpisodeCode"] = fmt.Sprintf("S%02dE%02d", fp.opts.TargetSeason, fp.opts.TargetEpisode)
		delete(attributes, "absoluteEpisodeNumber")
		delete(attributes, "targetAbsoluteEpisode")
		if fp.opts.TargetAbsoluteEpisode > 0 {
			attributes["absoluteEpisodeNumber"] = strconv.Itoa(fp.opts.TargetAbsoluteEpisode)
		}
	}
	delete(attributes, "mappedCatalogEpisode")
	delete(attributes, "mappedCatalogNumbering")
	delete(attributes, "episodeMappingSource")
	delete(attributes, "episodeSelectionAliases")

	// Revalidate these context-dependent year exceptions on every filtering pass.
	delete(fp.result.Attributes, "episodeSeasonYearMatch")
	delete(fp.result.Attributes, "episodeMappedYearMatch")

	// Log parsed info for first few results
	if fp.i < 5 {
		log.Printf("[filter] Parsed result[%d]: Title=%q -> ParsedTitle=%q, Year=%d, Seasons=%v, Episodes=%v, Complete=%v",
			fp.i, fp.result.Title, fp.parsed.Title, fp.parsed.Year, fp.parsed.Seasons, fp.parsed.Episodes, fp.parsed.Complete)
	}

	fp.isCompletePack = fp.parsed.Complete
	fp.episodeOpts = fp.opts
	return false
}
