package filter

import (
	"fmt"
	"log"
	"strconv"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/internal/mediaresolve"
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
