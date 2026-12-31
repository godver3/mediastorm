package indexer

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode"

	"novastream/config"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/utils/filter"

	"github.com/mozillazg/go-unidecode"
)

func composeQueryForSearch(title string, opts SearchOptions, parsed debrid.ParsedQuery) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}

	parts := []string{title}
	if parsed.Season > 0 && parsed.Episode > 0 {
		parts = append(parts, fmt.Sprintf("S%02dE%02d", parsed.Season, parsed.Episode))
	} else if parsed.Season > 0 && parsed.HasSeasonMatch {
		parts = append(parts, fmt.Sprintf("S%02d", parsed.Season))
	}

	if shouldIncludeYear(opts, parsed) {
		year := opts.Year
		if year == 0 {
			year = parsed.Year
		}
		if year > 0 {
			parts = append(parts, fmt.Sprintf("%d", year))
		}
	}

	return strings.Join(parts, " ")
}

func composeAbsoluteEpisodeQueries(title string, opts SearchOptions) []string {
	title = strings.TrimSpace(title)
	if title == "" || !opts.IsAnime || opts.AbsoluteEpisodeNumber <= 0 {
		return nil
	}

	episode := opts.AbsoluteEpisodeNumber
	return []string{
		fmt.Sprintf("%s %d", title, episode),
		fmt.Sprintf("%s EP%d", title, episode),
		fmt.Sprintf("%s E%d", title, episode),
	}
}

func shouldIncludeYear(opts SearchOptions, parsed debrid.ParsedQuery) bool {
	switch strings.ToLower(strings.TrimSpace(opts.MediaType)) {
	case "movie", "movies", "film", "films":
		return true
	}
	if parsed.MediaType == debrid.MediaTypeMovie {
		return true
	}
	if opts.Year > 0 && parsed.Year == 0 && !filter.ShouldFilter(opts.Query) {
		return true
	}
	return false
}

func titleVariants(title string) []string {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return nil
	}

	seen := make(map[string]struct{})
	var variants []string

	ascii := normalizeToASCII(trimmed)
	if ascii != "" {
		lowered := strings.ToLower(ascii)
		seen[lowered] = struct{}{}
		variants = append(variants, ascii)
	}

	if isASCIIString(trimmed) {
		lowered := strings.ToLower(trimmed)
		if _, exists := seen[lowered]; !exists {
			seen[lowered] = struct{}{}
			variants = append(variants, trimmed)
		}
	}
	return variants
}

func normalizeToASCII(value string) string {
	if value == "" {
		return ""
	}
	replacer := strings.NewReplacer(
		"¼", " 1/4 ", "½", " 1/2 ", "¾", " 3/4 ",
		"⅐", " 1/7 ", "⅑", " 1/9 ", "⅒", " 1/10 ",
		"⅓", " 1/3 ", "⅔", " 2/3 ", "⅕", " 1/5 ",
		"⅖", " 2/5 ", "⅗", " 3/5 ", "⅘", " 4/5 ",
		"⅙", " 1/6 ", "⅚", " 5/6 ", "⅛", " 1/8 ",
		"⅜", " 3/8 ", "⅝", " 5/8 ", "⅞", " 7/8 ",
		"–", "-", "—", "-", "−", "-",
		"•", " ", "…", " ", "：", ":",
		"，", ",", "！", "!", "？", "?",
		"’", "'", "、", " ",
	)
	ascii := replacer.Replace(value)
	ascii = strings.TrimSpace(unidecode.Unidecode(ascii))
	ascii = strings.Join(strings.Fields(ascii), " ")
	return ascii
}

const (
	defaultMaxDailyUsenetQueries = 5
	dailyUsenetPreferenceTTL     = 30 * 24 * time.Hour
)

type dailyUsenetCandidate struct {
	key         string
	description string
	query       string
	searchType  string
	title       string
	useID       bool
	season      string
	episode     string
}

func dailyUsenetCandidates(opts SearchOptions, parsed debrid.ParsedQuery, alternateTitles []string) []dailyUsenetCandidate {
	airDate, err := time.Parse("2006-01-02", strings.TrimSpace(opts.TargetAirDate))
	if err != nil {
		return nil
	}

	canonical := strings.TrimSpace(parsed.Title)
	if canonical == "" {
		canonical = strings.TrimSpace(opts.Query)
	}
	season := strconv.Itoa(airDate.Year())
	episode := airDate.Format("01/02")

	var candidates []dailyUsenetCandidate
	seen := make(map[string]struct{})
	add := func(candidate dailyUsenetCandidate) {
		if candidate.key == "" {
			return
		}
		if _, exists := seen[candidate.key]; exists {
			return
		}
		seen[candidate.key] = struct{}{}
		candidates = append(candidates, candidate)
	}

	if opts.TVDBID > 0 || strings.TrimSpace(opts.IMDBID) != "" {
		add(dailyUsenetCandidate{
			key:         "structured-id-date",
			description: "structured ID + air date",
			query:       opts.Query,
			searchType:  "tvsearch",
			useID:       true,
			season:      season,
			episode:     episode,
		})
	}

	if canonical != "" {
		add(dailyUsenetCandidate{
			key:         "structured-title-date:" + strings.ToLower(canonical),
			description: "canonical title + structured air date",
			query:       opts.Query,
			searchType:  "tvsearch",
			title:       canonical,
			season:      season,
			episode:     episode,
		})
		// Some indexers tokenize human broadcast dates differently from numeric
		// Newznab TV parameters. Keep both common forms inside the bounded tier
		// budget, and remember whichever one succeeds for later episodes.
		add(dailyUsenetCandidate{
			key:         "text-ordinal-date:" + strings.ToLower(canonical),
			description: "canonical title + ordinal human date",
			query:       fmt.Sprintf("%s %s %s %d", canonical, debrid.OrdinalDay(airDate.Day()), airDate.Format("Jan"), airDate.Year()),
			searchType:  "search",
		})
		add(dailyUsenetCandidate{
			key:         "text-human-date:" + strings.ToLower(canonical),
			description: "canonical title + human date",
			query:       fmt.Sprintf("%s %d %s %d", canonical, airDate.Day(), airDate.Format("Jan"), airDate.Year()),
			searchType:  "search",
		})
		add(dailyUsenetCandidate{
			key:         "text-season-episode:" + strings.ToLower(canonical),
			description: "canonical title + season/episode",
			query:       composeQueryForSearch(canonical, opts, parsed),
			searchType:  "search",
		})
	}

	for _, alternate := range alternateTitles {
		alternate = strings.TrimSpace(alternate)
		if alternate == "" {
			continue
		}
		add(dailyUsenetCandidate{
			key:         "structured-title-date:" + strings.ToLower(alternate),
			description: "alternate title + structured air date",
			query:       opts.Query,
			searchType:  "tvsearch",
			title:       alternate,
			season:      season,
			episode:     episode,
		})
		add(dailyUsenetCandidate{
			key:         "text-season-episode:" + strings.ToLower(alternate),
			description: "alternate title + season/episode",
			query:       composeQueryForSearch(alternate, opts, parsed),
			searchType:  "search",
		})
	}

	return candidates
}

func dailyUsenetSeriesKey(opts SearchOptions, parsed debrid.ParsedQuery) string {
	if opts.TVDBID > 0 {
		return "tvdb:" + strconv.FormatInt(opts.TVDBID, 10)
	}
	if imdbID := strings.ToLower(strings.TrimSpace(opts.IMDBID)); imdbID != "" {
		return "imdb:" + imdbID
	}
	title := strings.TrimSpace(parsed.Title)
	if title == "" {
		title = strings.TrimSpace(opts.Query)
	}
	return "title:" + normalizedUsenetReleaseTitle(title)
}

func dailyUsenetPreferenceKey(idx config.IndexerConfig, opts SearchOptions, parsed debrid.ParsedQuery) string {
	indexerID := strings.ToLower(strings.TrimSpace(idx.Name)) + "|" + strings.ToLower(strings.TrimSpace(idx.URL))
	return indexerID + "|" + dailyUsenetSeriesKey(opts, parsed)
}

func (s *Service) preferredDailyUsenetCandidate(key string) string {
	s.dailyUsenetMu.RLock()
	preference, ok := s.dailyUsenetPreferences[key]
	s.dailyUsenetMu.RUnlock()
	if !ok || time.Since(preference.updatedAt) > dailyUsenetPreferenceTTL {
		return ""
	}
	return preference.candidateKey
}

func (s *Service) rememberDailyUsenetCandidate(key, candidateKey string) {
	s.dailyUsenetMu.Lock()
	if s.dailyUsenetPreferences == nil {
		s.dailyUsenetPreferences = make(map[string]dailyUsenetPreference)
	}
	s.dailyUsenetPreferences[key] = dailyUsenetPreference{candidateKey: candidateKey, updatedAt: time.Now()}
	s.dailyUsenetMu.Unlock()
}

func prioritizeDailyUsenetCandidate(candidates []dailyUsenetCandidate, preferred string) []dailyUsenetCandidate {
	if preferred == "" {
		return candidates
	}
	for i := range candidates {
		if candidates[i].key != preferred || i == 0 {
			continue
		}
		ordered := make([]dailyUsenetCandidate, 0, len(candidates))
		ordered = append(ordered, candidates[i])
		ordered = append(ordered, candidates[:i]...)
		ordered = append(ordered, candidates[i+1:]...)
		return ordered
	}
	return candidates
}

// searchDailyUsenet runs bounded, per-indexer tiers for daily episodes. A tier
// is successful only when at least one result survives normal filtering. When
// returnRaw is true the successful tier's raw results are returned for the
// split scoring path, while filtering is still used to select the tier.
func (s *Service) searchDailyUsenet(ctx context.Context, settings config.Settings, opts SearchOptions, parsed debrid.ParsedQuery, alternateTitles, filterTitles []string, filterSettings models.FilterSettings, returnRaw bool) ([]models.NZBResult, error) {
	candidates := dailyUsenetCandidates(opts, parsed, alternateTitles)
	if len(candidates) == 0 {
		return nil, nil
	}

	maxAttempts := settings.Streaming.MaxDailyUsenetQueries
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxDailyUsenetQueries
	}

	var enabled []config.IndexerConfig
	for _, idx := range settings.Indexers {
		if !idx.Enabled {
			continue
		}
		t := strings.ToLower(strings.TrimSpace(idx.Type))
		if t == "" || t == "newznab" || t == "torznab" {
			enabled = append(enabled, idx)
		}
	}
	if len(enabled) == 0 {
		return nil, nil
	}

	type indexerResult struct {
		results []models.NZBResult
		err     error
	}
	resultsChan := make(chan indexerResult, len(enabled))
	for _, idx := range enabled {
		go func(ix config.IndexerConfig) {
			preferenceKey := dailyUsenetPreferenceKey(ix, opts, parsed)
			ordered := prioritizeDailyUsenetCandidate(candidates, s.preferredDailyUsenetCandidate(preferenceKey))
			ordered, requiredCount := reserveDailyTitleQueries(ordered, opts, parsed)
			budget := max(maxAttempts, requiredCount)
			if len(ordered) > budget {
				ordered = ordered[:budget]
			}
			// Shows classified as daily from TVDB genres (e.g. Game Show) are often
			// released with S##E## naming. Fallbacks run only if no date query matched.
			ordered = appendDailySeasonEpisodeFallbacks(ordered, candidates, opts, parsed)
			var matched []models.NZBResult

			var lastErr error
			successfulCalls := 0
			for attempt, candidate := range ordered {
				if attempt >= requiredCount && len(matched) > 0 {
					break
				}
				queryOpts := opts
				queryOpts.Query = candidate.query
				queryOpts.usenetSearchType = candidate.searchType
				queryOpts.usenetTitle = candidate.title
				queryOpts.usenetSeason = candidate.season
				queryOpts.usenetEpisode = candidate.episode
				queryOpts.usenetUseID = candidate.useID
				queryOpts.disableSeasonFallback = true

				log.Printf("[indexer/usenet] daily tier attempt %d/%d indexer=%q format=%q", attempt+1, len(ordered), ix.Name, candidate.description)
				raw, err := s.searchTorznab(ctx, ix, queryOpts)
				if err != nil {
					lastErr = keepBusyError(lastErr, err)
					continue
				}
				successfulCalls++
				if len(raw) == 0 {
					continue
				}

				filtered := s.applyUsenetFilteringWithSettings(raw, opts, parsed, debrid.ParseQueryWithYear(candidate.query, opts.Year), filterTitles, filterSettings)
				if opts.SkipFilter {
					filtered = raw
				}
				if len(filtered) == 0 {
					continue
				}

				s.rememberDailyUsenetCandidate(preferenceKey, candidate.key)
				log.Printf("[indexer/usenet] daily tier succeeded indexer=%q format=%q raw=%d usable=%d", ix.Name, candidate.description, len(raw), len(filtered))
				if returnRaw {
					matched = append(matched, raw...)
				} else {
					matched = append(matched, filtered...)
				}
			}

			if successfulCalls == 0 && lastErr != nil {
				resultsChan <- indexerResult{err: lastErr}
				return
			}
			matched, lastErr = partialIfBusy(matched, lastErr)
			resultsChan <- indexerResult{results: matched, err: lastErr}
		}(idx)
	}

	var merged []models.NZBResult
	var lastErr error
	successes := 0
	for range enabled {
		result := <-resultsChan
		if result.err != nil {
			lastErr = keepBusyError(lastErr, result.err)
			continue
		}
		successes++
		merged = append(merged, result.results...)
	}
	if len(merged) == 0 && successes == 0 && lastErr != nil {
		return nil, lastErr
	}
	deduped := dedupeUsenetResults(merged)
	if searchResultsIncomplete(merged) {
		markSearchIncomplete(deduped)
	}
	return partialIfBusy(deduped, lastErr)
}

func dedupeUsenetResults(results []models.NZBResult) []models.NZBResult {
	seen := make(map[string]struct{}, len(results))
	deduped := make([]models.NZBResult, 0, len(results))
	for _, result := range results {
		key := usenetResultDedupKey(result)
		if key == "" {
			deduped = append(deduped, result)
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, result)
	}
	return deduped
}

func isASCIIString(value string) bool {
	for _, r := range value {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return strings.TrimSpace(value) != ""
}
