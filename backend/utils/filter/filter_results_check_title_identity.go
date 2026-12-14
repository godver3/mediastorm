package filter

import (
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"

	"novastream/models"
)

func (fp *resultFilterPass) checkTitleIdentity() (done bool) {
	if fp.skipNameFiltering {
		// Do not present filename-derived identity as verified metadata.
		for _, key := range []string{"titleMatch", "yearMatch", "episodeReleaseYear", "episodeYearMatch", "episodeAirYearMatch"} {
			delete(fp.result.Attributes, key)
		}
	} else {
		// A provider title alias is valid only within its verified season.
		mapped, mappedRelease := releaseMappingForResult(fp.opts, fp.parsed)
		if mapped.ReleaseTitle == "" {
			mapped.ReleaseTitle = fp.opts.ExpectedTitle
		}
		releaseTitles := fp.candidateTitles
		if mappedRelease {
			releaseTitles = append(append([]string(nil), fp.candidateTitles...), mapped.ReleaseTitle)
		}
		// ptt-go reads a year that ends the title ("Paris 2024", "2012") as
		// the release year. Put it back when the title with it is one of the
		// expected titles.
		if title, ok := titleWithParsedYear(fp.parsed, releaseTitles); ok {
			parsedCopy := *fp.parsed
			parsedCopy.Title = title
			fp.parsed = &parsedCopy
		}
		name := strings.TrimSpace(strings.TrimSuffix(fp.parsed.Title, " *"))
		if title := nameInMultiNameRelease(fp.result.Title, releaseTitles, fp.opts.IsMovie, fp.opts.ExpectedYear); title != "" {
			name = title
		}
		if name != fp.parsed.Title {
			parsedCopy := *fp.parsed
			parsedCopy.Title = name
			fp.parsed = &parsedCopy
		}
		// Check title similarity
		titleSim, matchedTitle := bestTitleSimilarityForMedia(releaseTitles, fp.parsed.Title, fp.opts.IsMovie, fp.result.Title)
		if fp.i < 5 {
			ref := fp.opts.ExpectedTitle
			if matchedTitle != "" {
				ref = matchedTitle
			}
			log.Printf("[filter] Title similarity: %q vs %q = %.2f%%",
				ref, fp.parsed.Title, titleSim*100)
		}

		if titleSim < MinTitleSimilarity {
			reason := fmt.Sprintf("title similarity %.0f%% < %.0f%% (parsed: '%s')", titleSim*100, MinTitleSimilarity*100, fp.parsed.Title)
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}
		if missesTitleYear(fp.result.Title, fp.parsed.Title, matchedTitle, fp.opts.ExpectedYear) {
			reason := fmt.Sprintf("title lacks the year in expected title %q (parsed: '%s')", matchedTitle, fp.parsed.Title)
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}
		titleIdentityStrong := isStrongTitleIdentity(fp.parsed.Title, matchedTitle, titleSim)
		if !titleIdentityStrong && rawTitleHasStrongIdentity(fp.result.Title, matchedTitle) {
			titleIdentityStrong = true
		}
		if titleIdentityStrong {
			fp.result.Attributes["titleMatch"] = "strong"
		} else {
			fp.result.Attributes["titleMatch"] = "loose"
		}

		expectedCountry := NormalizeCountryCode(fp.opts.ExpectedCountry)
		releaseCountry := NormalizeCountryCode(fp.parsed.Country)
		if expectedCountry != "" {
			fp.result.Attributes["expectedCountry"] = expectedCountry
		}
		if expectedCountry != "" && releaseCountry != "" {
			fp.result.Attributes["releaseCountry"] = releaseCountry
			if releaseCountry != expectedCountry {
				reason := fmt.Sprintf("explicit country %s does not match expected %s", strings.ToUpper(fp.parsed.Country), expectedCountry)
				log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
				fp.reject(fp.result, reason)
				return true
			}
			fp.result.Attributes["countryMatch"] = "true"
		}

		// ptt-go does not recognize some common anime absolute formats, such as
		// "Title-01" and "Title 01". Recover a lone numeric suffix after the
		// matched series title before applying title-extension and episode checks.
		inferredAbsoluteEpisode := false
		if !fp.opts.IsMovie && fp.opts.TargetAbsoluteEpisode > 0 && len(fp.parsed.Episodes) == 0 {
			if episode, ok := trailingAbsoluteEpisode(fp.parsed.Title, matchedTitle); ok {
				parsedCopy := *fp.parsed
				parsedCopy.Episodes = []int{episode}
				fp.parsed = &parsedCopy
				inferredAbsoluteEpisode = true
			}
		}

		if !fp.opts.IsMovie {
			if episodes, ok := recoverEpisodeRange(fp.result.Title, fp.parsed.Episodes); ok {
				parsedCopy := *fp.parsed
				parsedCopy.Episodes = episodes
				fp.parsed = &parsedCopy
			}
		}
		if hasNonVideoMarker(fp.result.Title, matchedTitle) {
			reason := "result is reading material, not a video release"
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}

		if !fp.opts.IsMovie && fp.opts.TargetSeason > 0 && (fp.opts.TargetEpisode > 0 || fp.opts.TargetAbsoluteEpisode > 0) && hasEpisodeSideContentMarker(fp.result.Title, matchedTitle) {
			reason := "result is side content, not a regular series episode"
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}
		if !fp.opts.IsMovie && fp.opts.IsAnime && fp.opts.TargetSeason > 0 && len(fp.parsed.Seasons) == 0 {
			if installment, ok := animeReleaseInstallment(fp.parsed.Title, fp.opts.ExpectedTitle, fp.parsed.Episodes, fp.opts.EpisodeResolver); ok {
				reason := ""
				switch {
				case installment.season == 0:
					if fp.opts.TargetSeason == 1 {
						reason = fmt.Sprintf("release names a later installment (%q) but target is S01", installment.marker)
					}
				case installment.season != fp.opts.TargetSeason:
					reason = fmt.Sprintf("release names season %d (%q) but target is S%02d", installment.season, installment.marker, fp.opts.TargetSeason)
				case installment.laterPart:
					reason = fmt.Sprintf("release restarts numbering for a later part of season %d (%q); its offset is unknown", installment.season, installment.marker)
				case !slices.Contains(fp.parsed.Episodes, fp.opts.TargetAbsoluteEpisode) || fp.opts.TargetAbsoluteEpisode == 0:
					// Episodes count within the named season, not from the series start.
					parsedCopy := *fp.parsed
					parsedCopy.Seasons = []int{installment.season}
					fp.parsed = &parsedCopy
				}
				if reason != "" {
					log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
					fp.reject(fp.result, reason)
					return true
				}
			}
		}
		if !fp.opts.IsMovie && !inferredAbsoluteEpisode && isSeriesPrefixExtensionMismatch(fp.parsed.Title, matchedTitle, fp.opts.IsAnime) {
			reason := fmt.Sprintf("parsed title %q extends expected title %q", fp.parsed.Title, matchedTitle)
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}
		if len(fp.expectedFormulaOneTerms) > 0 && !formulaOneEventTermsMatch(fp.result.Title, fp.expectedFormulaOneTerms) {
			reason := fmt.Sprintf("missing Formula 1 event terms %v", fp.expectedFormulaOneTerms)
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}

		// Filter by media type using season/episode/volume detection
		// TV shows have seasons/episodes/volumes or are marked as complete packs, movies don't
		// Volumes are common in anime DVD/BD releases (e.g., "Vol 01", "Vol.1-6")
		// ptt-go reads a number-only movie title ("1917", "300") as an
		// episode number. That number is the title, not a TV pattern.
		if fp.opts.IsMovie && episodesAreTitleNumbers(fp.parsed, matchedTitle, fp.opts.ExpectedYear) {
			parsedCopy := *fp.parsed
			parsedCopy.Episodes = nil
			fp.parsed = &parsedCopy
		}
		hasTVPattern := len(fp.parsed.Seasons) > 0 || len(fp.parsed.Episodes) > 0 || len(fp.parsed.Volumes) > 0
		hasEpisodeResolver := fp.opts.EpisodeResolver != nil

		if fp.opts.IsMovie && hasTVPattern {
			reason := fmt.Sprintf("movie result has TV pattern (S%v E%v)", fp.parsed.Seasons, fp.parsed.Episodes)
			log.Printf("[filter] Rejecting %q: searching for movie but result has TV pattern (seasons=%v, episodes=%v, volumes=%v)",
				fp.result.Title, fp.parsed.Seasons, fp.parsed.Episodes, fp.parsed.Volumes)
			fp.reject(fp.result, reason)
			return true
		}

		formulaOneEventYear, formulaOneEventNumbers, hasFormulaOneEventInfo := parseFormulaOneEvents(fp.result.Title)
		hasFormulaOneEvent := !fp.opts.IsMovie && hasFormulaOneEventInfo && formulaOneEventYear == fp.opts.TargetSeason && slices.Contains(formulaOneEventNumbers, fp.opts.TargetEpisode)

		if !fp.opts.IsMovie && hasFormulaOneEventInfo && formulaOneEventYear == fp.opts.TargetSeason && fp.opts.TargetEpisode > 0 && !slices.Contains(formulaOneEventNumbers, fp.opts.TargetEpisode) {
			reason := fmt.Sprintf("Formula 1 event %v does not match target S%04dE%02d", formulaOneEventNumbers, fp.opts.TargetSeason, fp.opts.TargetEpisode)
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}

		if !fp.opts.IsMovie && !hasTVPattern && !fp.isCompletePack && !fp.hasDailyDate && !hasFormulaOneEvent &&
			(!hasEpisodeResolver || !isPlausibleEpisodeLessPack(fp.result.Title, fp.parsed.Title, matchedTitle)) {
			reason := "no episode info or credible series-pack marker for TV show"
			log.Printf("[filter] Rejecting %q: searching for TV show but result has no season/episode info",
				fp.result.Title)
			fp.reject(fp.result, reason)
			return true
		}

		// Target episode filtering for TV shows
		// This rejects season packs and episodes that obviously can't contain the target episode
		// Skip this check for daily shows with matching dates - they use date-based matching instead
		if !fp.opts.IsMovie && (fp.opts.TargetSeason > 0 || fp.opts.TargetEpisode > 0 || fp.opts.TargetAbsoluteEpisode > 0) && !fp.hasDailyDate && !hasFormulaOneEvent {
			// Episodes and packs of the known anthology season use provider
			// numbering. Other seasons and multi-season packs stay unchanged.
			if mappedRelease {
				fp.episodeOpts.TargetSeason = mapped.Season
				fp.episodeOpts.TargetEpisode = mapped.Episode
				fp.episodeOpts.TargetAbsoluteEpisode = mapped.AbsoluteEpisode
				fp.episodeOpts.EpisodeResolver = NewSeriesEpisodeResolver(map[int]int{mapped.Season: mapped.SeasonEpisodeCount})
			}
			if rejected, reason := shouldRejectByTargetEpisode(fp.result.Title, fp.parsed, fp.episodeOpts); rejected {
				log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
				fp.reject(fp.result, reason)
				return true
			}
			if mappedRelease {
				// File-selection hints follow the release's numbering; the
				// selected title and history episode remain in TMDB order.
				fp.result.Attributes["targetSeason"] = strconv.Itoa(mapped.Season)
				fp.result.Attributes["targetEpisode"] = strconv.Itoa(mapped.Episode)
				fp.result.Attributes["targetEpisodeCode"] = fmt.Sprintf("S%02dE%02d", mapped.Season, mapped.Episode)
				delete(fp.result.Attributes, "absoluteEpisodeNumber")
				delete(fp.result.Attributes, "targetAbsoluteEpisode")
				fp.result.Attributes["mappedCatalogNumbering"] = models.EpisodeNumberingKey(fp.opts.Numbering)
				fp.result.Attributes["mappedCatalogEpisode"] = fmt.Sprintf("S%02dE%02d", fp.opts.TargetSeason, fp.opts.TargetEpisode)
				fp.result.Attributes["episodeMappingSource"] = mapped.Source
				if mapped.AbsoluteEpisode > 0 {
					fp.result.Attributes["absoluteEpisodeNumber"] = strconv.Itoa(mapped.AbsoluteEpisode)
				}
			}
		}

		if fp.opts.SeasonPacksOnly && !fp.opts.IsMovie {
			if rejected, reason := shouldRejectNonSeasonPack(fp.parsed, fp.isCompletePack, fp.hasDailyDate, fp.episodeOpts); rejected {
				log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
				fp.reject(fp.result, reason)
				return true
			}
		}

		// Check year for all media types (movies and series)
		if fp.opts.ExpectedYear > 0 {
			parsedYear := releaseYearOutsideTitle(fp.result.Title, fp.parsed.Year, fp.opts.IsMovie, titleYears([]string{fp.opts.ExpectedTitle, matchedTitle}, fp.opts.ExpectedYear))
			if parsedYear == 0 {
				parsedYear = matchingYearFromRange(fp.result.Title, fp.opts.ExpectedYear)
			}
			if parsedYear > 0 {
				yearDiff := abs(fp.opts.ExpectedYear - parsedYear)
				seriesYearMatch := yearDiff <= MaxYearDifference
				// Also accept if the parsed year matches the episode's air year (±1)
				// This handles shows where S02 airs years after the series premiere
				episodeYearMatch := fp.opts.EpisodeAirYear > 0 && abs(fp.opts.EpisodeAirYear-parsedYear) <= MaxYearDifference
				seasonYearMatch := !fp.opts.IsMovie && fp.opts.TargetSeason > 0 && fp.opts.SeasonPremiereYear > 0 && abs(fp.opts.SeasonPremiereYear-parsedYear) <= MaxYearDifference
				formulaOneSeasonYearMatch := hasFormulaOneEvent && fp.opts.TargetSeason > 1900 && parsedYear == fp.opts.TargetSeason
				mappedYearMatch := mappedRelease && mapped.Year > 0 && parsedYear == mapped.Year
				if yearDiff > MaxYearDifference && !episodeYearMatch && !seasonYearMatch && !formulaOneSeasonYearMatch && !mappedYearMatch {
					reason := fmt.Sprintf("year difference %d > %d (expected: %d, got: %d)", yearDiff, MaxYearDifference, fp.opts.ExpectedYear, parsedYear)
					log.Printf("[filter] Rejecting %q: %s, episodeAirYear: %d",
						fp.result.Title, reason, fp.opts.EpisodeAirYear)
					fp.reject(fp.result, reason)
					return true
				}
				if !titleIdentityStrong {
					reason := fmt.Sprintf("matched year %d but title identity is loose (parsed: '%s', expected: '%s')", parsedYear, fp.parsed.Title, matchedTitle)
					log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
					fp.reject(fp.result, reason)
					return true
				}
				if seriesYearMatch {
					fp.result.Attributes["yearMatch"] = "true"
				}
				// A confirmed year is especially valuable for a targeted episode
				// search when a different series year also survives filtering. Preserve
				// the parsed year so ranking can make that decision over the complete
				// passed result set. Preserve accepted season and mapped years as
				// valid alternatives so ranking does not mistake them for reboots.
				if !fp.opts.IsMovie && (fp.opts.TargetEpisode > 0 || fp.opts.TargetAbsoluteEpisode > 0 || fp.opts.TargetAirDate != "") {
					fp.result.Attributes["episodeReleaseYear"] = strconv.Itoa(parsedYear)
					if seasonYearMatch {
						fp.result.Attributes["episodeSeasonYearMatch"] = "true"
					}
					if mappedYearMatch {
						fp.result.Attributes["episodeMappedYearMatch"] = "true"
					}
					if seriesYearMatch {
						fp.result.Attributes["episodeYearMatch"] = "true"
					} else if episodeYearMatch {
						fp.result.Attributes["episodeAirYearMatch"] = "true"
					}
				}
				if episodeYearMatch && yearDiff > MaxYearDifference {
					log.Printf("[filter] Accepted %q: year %d matches episode air year %d (series year: %d)",
						fp.result.Title, parsedYear, fp.opts.EpisodeAirYear, fp.opts.ExpectedYear)
				}
			} else {
				// Missing years are normal in release names, especially for TV
				// episodes. Keep them neutral; only an explicitly wrong parsed year
				// is rejected above.
				log.Printf("[filter] Could not parse year from title %q, keeping without year preference", fp.result.Title)
			}
		}

	}
	return false
}
