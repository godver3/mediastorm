package indexer

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
	"unicode"

	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"
)

func (s *Service) resolveAlternateTitles(ctx context.Context, opts SearchOptions, metadataLang string, maxAlternates int) []string {
	// The details handler may already have hydrated provider aliases. Prefer
	// those so source lookup does not repeat metadata search or create an N+1
	// alias-fetch path.
	if len(opts.AlternateTitles) > 0 {
		parsed := debrid.ParseQueryWithYear(opts.Query, opts.Year)
		query := strings.TrimSpace(parsed.Title)
		if query == "" {
			query = strings.TrimSpace(opts.Query)
		}
		seen := map[string]struct{}{strings.ToLower(query): {}}
		aliases := make([]string, 0, len(opts.AlternateTitles))
		for _, alternate := range opts.AlternateTitles {
			value := strings.TrimSpace(alternate)
			if value == "" {
				continue
			}
			key := strings.ToLower(value)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			aliases = append(aliases, value)
		}
		if maxAlternates > 0 && len(aliases) > maxAlternates {
			aliases = aliases[:maxAlternates]
		}
		if len(aliases) > 0 {
			return aliases
		}
	}

	if s.metadata == nil {
		return nil
	}

	parsed := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	query := strings.TrimSpace(parsed.Title)
	if query == "" {
		query = strings.TrimSpace(opts.Query)
	}
	if query == "" {
		return nil
	}

	results, err := s.metadata.Search(ctx, query, opts.MediaType)
	if err != nil {
		log.Printf("[indexer] metadata search for aliases failed query=%q err=%v", query, err)
		return nil
	}
	if len(results) == 0 {
		return nil
	}

	var chosen *models.Title
	imdbID := strings.TrimSpace(opts.IMDBID)
	if imdbID != "" {
		for i := range results {
			if strings.EqualFold(strings.TrimSpace(results[i].Title.IMDBID), imdbID) {
				chosen = &results[i].Title
				break
			}
		}
	}
	if chosen == nil && opts.Year > 0 {
		for i := range results {
			year := results[i].Title.Year
			if year == 0 {
				continue
			}
			diff := opts.Year - year
			if diff < 0 {
				diff = -diff
			}
			if diff <= filter.MaxYearDifference {
				chosen = &results[i].Title
				break
			}
		}
	}
	if chosen == nil {
		chosen = &results[0].Title
	}

	type alternateTitleCandidate struct {
		value                     string
		language                  string
		languageMatch             bool
		releaseReady              bool
		asciiReleaseReady         bool
		romanizedOriginalLanguage bool
		providerAlias             bool
	}

	seen := make(map[string]struct{})
	candidateIndexes := make(map[string]int)
	// The canonical/query titles are already searched and should not consume an
	// alternate-title slot when an aliases endpoint returns them again.
	seen[strings.ToLower(query)] = struct{}{}
	if canonical := strings.TrimSpace(chosen.Name); canonical != "" {
		seen[strings.ToLower(canonical)] = struct{}{}
	}

	var candidates []alternateTitleCandidate
	add := func(value, language string, languageMatch, originalLanguage, providerAlias bool) {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return
		}
		lowered := strings.ToLower(trimmed)
		if _, exists := seen[lowered]; exists {
			// Search translations frequently arrive without language metadata and
			// are repeated by the aliases endpoint with a useful language tag.
			// Enrich the existing candidate instead of losing that information to
			// deduplication, so daily-query filtering can make the right decision.
			if index, ok := candidateIndexes[lowered]; ok {
				normalizedLanguage := strings.ToLower(strings.TrimSpace(language))
				if candidates[index].language == "" && normalizedLanguage != "" {
					candidates[index].language = normalizedLanguage
				}
				candidates[index].languageMatch = candidates[index].languageMatch || languageMatch
				candidates[index].romanizedOriginalLanguage = candidates[index].romanizedOriginalLanguage ||
					(opts.IsAnime && originalLanguage && candidates[index].releaseReady)
				candidates[index].providerAlias = candidates[index].providerAlias || providerAlias
			}
			return
		}
		seen[lowered] = struct{}{}
		releaseReady := isReleaseFriendlyTitle(trimmed)
		candidateIndexes[lowered] = len(candidates)
		candidates = append(candidates, alternateTitleCandidate{
			value:                     trimmed,
			language:                  strings.ToLower(strings.TrimSpace(language)),
			languageMatch:             languageMatch,
			releaseReady:              releaseReady,
			asciiReleaseReady:         releaseReady && isASCIIString(trimmed),
			romanizedOriginalLanguage: opts.IsAnime && originalLanguage && releaseReady,
			providerAlias:             providerAlias,
		})
	}
	add(chosen.OriginalName, chosen.Language, false, true, false)
	for _, alt := range chosen.AlternateTitles {
		add(alt, "", false, false, false)
	}

	// Fetch full TVDB aliases (international titles) if the metadata service
	// supports it. The search API translations are often incomplete — the
	// aliases endpoint has all known alternate titles across languages.
	// Aliases matching the user's metadata language are added first.
	var langAliases []models.LanguageAlias
	if aliasSvc, ok := s.metadata.(metadataTitleAliasService); ok {
		langAliases = aliasSvc.FetchAliasesForTitle(ctx, chosen.MediaType, chosen.TMDBID, chosen.TVDBID)
	} else if aliasSvc, ok := s.metadata.(metadataAliasService); ok && chosen.TVDBID > 0 {
		langAliases = aliasSvc.FetchAliasesWithLanguage(chosen.MediaType, chosen.TVDBID)
	}
	if len(langAliases) > 0 {
		lang := strings.ToLower(strings.TrimSpace(metadataLang))
		originalLang := strings.ToLower(strings.TrimSpace(chosen.Language))
		var langMatched, others []string
		aliasLanguages := make(map[string]string, len(langAliases))
		for _, la := range langAliases {
			aliasLanguages[strings.ToLower(strings.TrimSpace(la.Name))] = strings.ToLower(strings.TrimSpace(la.Language))
			if lang != "" && strings.ToLower(strings.TrimSpace(la.Language)) == lang {
				langMatched = append(langMatched, la.Name)
			} else {
				others = append(others, la.Name)
			}
		}
		for _, a := range langMatched {
			aliasLang := aliasLanguages[strings.ToLower(strings.TrimSpace(a))]
			add(a, aliasLang, true, originalLang != "" && aliasLang == originalLang, true)
		}
		for _, a := range others {
			aliasLang := aliasLanguages[strings.ToLower(strings.TrimSpace(a))]
			add(a, aliasLang, false, originalLang != "" && aliasLang == originalLang, true)
		}
	}

	// Daily searches have a deliberately small query budget. Do not spend it on
	// translated aliases in unrelated, explicitly tagged languages when the
	// canonical title is already release-friendly. Dedicated provider aliases
	// without a language tag are retained only when ASCII-safe; untagged search
	// translations are display names and are not useful release queries.
	if opts.IsDaily && isReleaseFriendlyTitle(chosen.Name) {
		metadataLanguage := strings.ToLower(strings.TrimSpace(metadataLang))
		originalLanguage := strings.ToLower(strings.TrimSpace(chosen.Language))
		filtered := candidates[:0]
		for _, candidate := range candidates {
			if candidate.language == "" {
				// Untagged search translations are usually arbitrary localized
				// display names. Only retain an untagged alias from the dedicated
				// aliases endpoint when it is ASCII-safe for release searches.
				if candidate.providerAlias && candidate.asciiReleaseReady {
					filtered = append(filtered, candidate)
				}
				continue
			}
			if candidate.language == metadataLanguage || candidate.language == originalLanguage || candidate.romanizedOriginalLanguage {
				filtered = append(filtered, candidate)
			}
		}
		candidates = filtered
	}

	// Alias APIs often return a native-script original before a provider-supplied
	// romanized title. Generic transliteration of CJK text can produce the wrong
	// reading for release searches (for example Japanese kanji transliterated as
	// Chinese). For anime, a Latin-script alias tagged with the title's original
	// language is the strongest release-name signal and outranks translated
	// metadata-language aliases. Otherwise retain metadata-language priority,
	// then prefer release-friendly Latin titles. Stable sorting preserves provider
	// order within each quality tier.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].romanizedOriginalLanguage != candidates[j].romanizedOriginalLanguage {
			return candidates[i].romanizedOriginalLanguage
		}
		if candidates[i].romanizedOriginalLanguage && candidates[i].asciiReleaseReady != candidates[j].asciiReleaseReady {
			return candidates[i].asciiReleaseReady
		}
		if candidates[i].languageMatch != candidates[j].languageMatch {
			return candidates[i].languageMatch
		}
		if candidates[i].releaseReady != candidates[j].releaseReady {
			return candidates[i].releaseReady
		}
		return false
	})

	aliases := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		aliases = append(aliases, candidate.value)
	}

	if maxAlternates > 0 && len(aliases) > maxAlternates {
		log.Printf("[indexer] capping alternate titles from %d to %d for %q", len(aliases), maxAlternates, opts.Query)
		aliases = aliases[:maxAlternates]
	}

	if len(aliases) == 0 {
		return nil
	}
	return aliases
}

func buildTitleSearchQueries(opts SearchOptions, parsed debrid.ParsedQuery, titles []string) []string {
	seen := make(map[string]struct{})
	var queries []string
	for _, title := range titles {
		for _, variant := range titleVariants(title) {
			query := strings.TrimSpace(composeQueryForSearch(variant, opts, parsed))
			if query == "" {
				continue
			}
			key := strings.ToLower(query)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			queries = append(queries, query)
			for _, absolute := range composeAbsoluteEpisodeQueries(variant, opts) {
				absolute = strings.TrimSpace(absolute)
				absoluteKey := strings.ToLower(absolute)
				if absolute == "" {
					continue
				}
				if _, exists := seen[absoluteKey]; exists {
					continue
				}
				seen[absoluteKey] = struct{}{}
				queries = append(queries, absolute)
			}
		}
	}
	return queries
}

// combineFilterTitles deduplicates title names while preserving priority order.
func combineFilterTitles(titleLists ...[]string) []string {
	seen := make(map[string]struct{})
	var combined []string
	for _, titles := range titleLists {
		for _, title := range titles {
			trimmed := strings.TrimSpace(title)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			combined = append(combined, trimmed)
		}
	}
	return combined
}

func isReleaseFriendlyTitle(value string) bool {
	hasLetter := false
	for _, r := range value {
		if !unicode.IsLetter(r) {
			continue
		}
		hasLetter = true
		if !unicode.In(r, unicode.Latin) {
			return false
		}
	}
	return hasLetter
}

func buildSearchQueries(opts SearchOptions, parsed debrid.ParsedQuery, alternateTitles []string) []string {
	if opts.SeasonPacksOnly && parsed.HasSeasonMatch {
		// ParseQuery defaults season-only queries to E01; searching "Title
		// S01E01" for a season pack only surfaces single first episodes.
		parsed.Episode = 0
	}
	seen := make(map[string]struct{})
	var queries []string
	addQuery := func(q string) {
		trimmed := strings.TrimSpace(q)
		if trimmed == "" {
			return
		}
		lowered := strings.ToLower(trimmed)
		if _, exists := seen[lowered]; exists {
			return
		}
		seen[lowered] = struct{}{}
		queries = append(queries, trimmed)
	}

	// For daily shows, prioritize date-based queries over S##E## format
	// Scene releases use format: "Show.Name.2026.01.21.Guest.Name.mkv"
	if opts.IsDaily && opts.TargetAirDate != "" {
		dateParts := strings.Split(opts.TargetAirDate, "-")
		if len(dateParts) == 3 {
			year := dateParts[0]
			month := dateParts[1]
			day := dateParts[2]

			// Add date-format queries FIRST (highest priority)
			addDateQueries := func(title string) {
				title = strings.TrimSpace(title)
				if title == "" {
					return
				}
				// Format: "Title 2026.01.21" (dot-separated, most common in scene releases)
				addQuery(fmt.Sprintf("%s %s.%s.%s", title, year, month, day))
				// Format: "Title 2026 01 21" (space-separated)
				addQuery(fmt.Sprintf("%s %s %s %s", title, year, month, day))
				// Human date formats are used by some indexers and cannot always be
				// discovered through a numeric-date query.
				if airDate, err := time.Parse("2006-01-02", opts.TargetAirDate); err == nil {
					addQuery(fmt.Sprintf("%s %s %s %d", title, debrid.OrdinalDay(airDate.Day()), airDate.Format("Jan"), airDate.Year()))
					addQuery(fmt.Sprintf("%s %d %s %d", title, airDate.Day(), airDate.Format("Jan"), airDate.Year()))
				}
			}

			addDateQueries(parsed.Title)
			for _, alt := range alternateTitles {
				addDateQueries(alt)
			}

			log.Printf("[indexer] Added date-based queries for daily show (priority): date=%s", opts.TargetAirDate)
		}
	}

	if eventQuery := debrid.SportsEventSearchQuery(parsed.Title); eventQuery != "" {
		addQuery(eventQuery)
	}

	// Add both catalog and explicitly mapped provider queries.
	addQuery(opts.Query)
	if parsed.MediaType == debrid.MediaTypeSeries {
		for _, mapped := range mediaidentity.ReleaseEpisodeAliases(opts.TitleID, parsed.Season, parsed.Episode, opts.Numbering) {
			if mapped.ReleaseTitle == "" {
				mapped.ReleaseTitle = parsed.Title
			}
			addQuery(fmt.Sprintf("%s S%02dE%02d", mapped.ReleaseTitle, mapped.Season, mapped.Episode))
			addQuery(fmt.Sprintf("%s S%02d", mapped.ReleaseTitle, mapped.Season))
		}
	}

	// Add S##E## variants (for non-daily shows, or as fallback for daily shows)
	addVariants := func(title string) {
		for _, variant := range titleVariants(title) {
			composed := composeQueryForSearch(variant, opts, parsed)
			addQuery(composed)
			for _, absolute := range composeAbsoluteEpisodeQueries(variant, opts) {
				addQuery(absolute)
			}
		}
	}

	addVariants(parsed.Title)
	for _, alt := range alternateTitles {
		addVariants(alt)
	}

	return queries
}
