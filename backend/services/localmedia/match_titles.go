package localmedia

import (
	"cmp"
	"context"
	"errors"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"novastream/models"
)

// Which title a file name means: the search for it, and the choice among the
// titles found.

const (
	matchedConfidence = 0.82
	unsureConfidence  = 0.81 // at most, when another title is as likely
	lowConfidence     = 0.58
	// otherNameScore is a release named exactly like a title is called
	// elsewhere (its original name, a translation), a little less than a
	// release named like the title itself.
	otherNameScore = 0.93
	// maxSeasonChecks limits how many series of one name are looked up.
	maxSeasonChecks = 4
	// matchRetryInterval is how often a file that was not matched for sure is
	// looked up again.
	matchRetryInterval = 24 * time.Hour
	// maxFailedTries in a row end the lookups of unchanged files in a scan: the
	// metadata provider is offline. The next scans leave out the files that
	// failed until one gets through, so that they do not hold up the others.
	maxFailedTries = 3
	// lateEpisodes is how many episodes of a running season the metadata
	// provider may not list yet.
	lateEpisodes = 2
)

func (s *Service) matchMetadata(ctx context.Context, libraryType models.LocalMediaLibraryType, detected detectedTitle, metadataCache *scanMetadataCache) localMediaMatch {
	if directMatch := s.matchMetadataByExternalIDs(ctx, libraryType, detected, metadataCache); directMatch.status != "" {
		return directMatch
	}

	mediaType := "movie"
	if libraryType == models.LocalMediaLibraryTypeShow {
		mediaType = "series"
	}

	match := localMediaMatch{status: models.LocalMediaMatchStatusUnmatched}
	var title models.Title
	var titleScore float64
	for _, query := range titleQueries(detected.title) {
		results, err := s.searchTitles(ctx, query, mediaType, metadataCache)
		if err != nil {
			match.incomplete = true
			continue
		}
		if len(results) == 0 {
			continue
		}
		best, score, complete := s.pickTitle(ctx, libraryType, detected, results, metadataCache)
		match.incomplete = match.incomplete || !complete
		if match.titleID != "" && score <= titleScore {
			continue
		}
		title, titleScore = best, score
		match = localMediaMatch{
			incomplete: match.incomplete,
			status:     models.LocalMediaMatchStatusUnmatched,
			confidence: roundConfidence(score),
			titleID:    best.ID,
			mediaType:  best.MediaType,
			name:       best.Name,
			year:       best.Year,
		}
		if score >= lowConfidence {
			match.status = models.LocalMediaMatchStatusLowConfidence
		}
		if score >= matchedConfidence {
			match.status = models.LocalMediaMatchStatusMatched
			break
		}
	}
	if match.status != models.LocalMediaMatchStatusUnmatched {
		match.metadata = s.fetchMetadataDetails(ctx, title, metadataCache)
	}
	return match
}

// titleSearch and seriesSeasons are answers of the metadata provider, kept for
// a scan with their errors: it is slow to fail.
type titleSearch struct {
	results []models.SearchResult
	err     error
}

type seriesSeasons struct {
	seasons []models.SeriesSeason
	err     error
}

// searchTitles searches once per scan for each name: a season's files share it.
func (s *Service) searchTitles(ctx context.Context, query, mediaType string, metadataCache *scanMetadataCache) ([]models.SearchResult, error) {
	key := mediaType + ":" + query
	metadataCache.mu.Lock()
	search, ok := metadataCache.searches[key]
	metadataCache.mu.Unlock()
	if ok {
		return search.results, search.err
	}
	search.results, search.err = s.metadata.Search(ctx, query, mediaType)
	metadataCache.mu.Lock()
	defer metadataCache.mu.Unlock()
	if metadataCache.searches == nil {
		metadataCache.searches = make(map[string]titleSearch)
	}
	metadataCache.searches[key] = search
	return search.results, search.err
}

// pickTitle returns the title that fits best and how well it does. Release
// names rarely give a series' year, so of several series with that name the
// one that has most of the season's files is meant, and an only one that has
// the episode is certain. It reports false when a lookup failed that matters.
func (s *Service) pickTitle(ctx context.Context, libraryType models.LocalMediaLibraryType, detected detectedTitle, results []models.SearchResult, metadataCache *scanMetadataCache) (models.Title, float64, bool) {
	best := results[0]
	for _, result := range results[1:] {
		if metadataConfidence(detected, result) > metadataConfidence(detected, best) {
			best = result
		}
	}
	if titleNameScore(detected.title, best.Title) >= otherNameScore {
		if namesakes := titleNamesakes(libraryType, detected, results); len(namesakes) > 0 {
			best = namesakes[0]
			if libraryType == models.LocalMediaLibraryTypeShow && detected.season > 0 && (len(namesakes) > 1 || metadataConfidence(detected, best) < matchedConfidence) {
				return s.pickSeries(ctx, detected, namesakes, metadataCache)
			}
		}
	}
	return best.Title, metadataConfidence(detected, best), true
}

// pickSeries is pickTitle among series called what the release is named after,
// the best fitting one first.
func (s *Service) pickSeries(ctx context.Context, detected detectedTitle, namesakes []models.SearchResult, metadataCache *scanMetadataCache) (models.Title, float64, bool) {
	episodes := detected.seasonFiles
	if len(episodes) == 0 && detected.episode > 0 {
		episodes = []int{detected.episode}
	}
	allAsked, failed := len(namesakes) <= maxSeasonChecks, false
	var pick *models.SearchResult
	var having []models.SearchResult // the detected episode, or the season when none is named
	pickHasIt, pickCovers, bestRuns := false, -1, false
	for i := range namesakes[:min(len(namesakes), maxSeasonChecks)] {
		namesake := namesakes[i]
		seasons, err := s.seasonsOf(ctx, namesake.Title, metadataCache)
		if err != nil {
			failed = true
			continue
		}
		listed, known := seasonEpisodes(seasons, detected.season)
		hasIt := known && (detected.episode <= 0 || slices.Contains(listed, detected.episode))
		if hasIt {
			having = append(having, namesake)
		}
		covers := -1
		if known {
			covers = 0
			for _, episode := range episodes {
				if slices.Contains(listed, episode) {
					covers++
				}
			}
		}
		if i == 0 {
			// Another one must be clearly ahead: numbers differ a little.
			bestRuns = mayRunOn(seasons, detected.season, listed, episodes) || (covers > 0 && (len(episodes)-covers)*3 <= len(episodes))
		}
		if pick == nil || (covers > pickCovers && !bestRuns) {
			pick, pickHasIt, pickCovers = &namesakes[i], hasIt, covers
		}
	}
	if pick == nil {
		return namesakes[0].Title, metadataConfidence(detected, namesakes[0]), false
	}
	score := metadataConfidence(detected, *pick)
	switch {
	case failed && (!pickHasIt || pick.Title.ID != namesakes[0].Title.ID):
		// It may be the one that could not be looked up.
		return pick.Title, min(score, unsureConfidence), false
	case !pickHasIt && slices.ContainsFunc(having, func(other models.SearchResult) bool { return !oneSeries([]models.SearchResult{*pick, other}) }):
		return pick.Title, min(score, unsureConfidence), true
	case pickHasIt && allAsked && !failed && (oneSeries(having) || pickCovers > lateEpisodes && pick.Title.ID != namesakes[0].Title.ID):
		return pick.Title, max(score, matchedConfidence), true
	}
	return pick.Title, score, true
}

// oneSeries reports whether results are one series, possibly listed by several
// metadata providers.
func oneSeries(results []models.SearchResult) bool {
	return !slices.ContainsFunc(results[1:], func(result models.SearchResult) bool {
		return result.Title.Year == 0 || result.Title.Year != results[0].Title.Year || !sameName(result.Title.Name, results[0].Title.Name)
	})
}

// titleNamesakes lists the titles called what a release is named after, best
// first. A title that is only called so elsewhere comes after one that is
// called so itself, unless that is an unlikely series or of another year.
func titleNamesakes(libraryType models.LocalMediaLibraryType, detected detectedTitle, results []models.SearchResult) []models.SearchResult {
	type namesake struct {
		result         models.SearchResult
		rank           float64
		itself, inYear bool
	}
	var namesakes []namesake
	itselfRank := 0.0
	for _, result := range results {
		year := result.Title.Year
		if titleNameScore(detected.title, result.Title) < otherNameScore || (detected.year > 0 && year > 0 && absInt(detected.year-year) > 1) {
			continue
		}
		found := namesake{result: result, rank: metadataConfidence(detected, result), itself: sameName(detected.title, result.Title.Name), inYear: detected.year == 0 || year == detected.year}
		if found.itself && found.inYear {
			itselfRank = max(itselfRank, found.rank)
		}
		namesakes = append(namesakes, found)
	}
	if itselfRank >= matchedConfidence || detected.year > 0 || libraryType == models.LocalMediaLibraryTypeMovie {
		for i := range namesakes {
			if itselfRank > 0 && namesakes[i].inYear && !namesakes[i].itself {
				namesakes[i].rank = min(namesakes[i].rank, itselfRank-0.001)
			}
		}
	}
	slices.SortStableFunc(namesakes, func(a, b namesake) int { return cmp.Compare(b.rank, a.rank) })
	sorted := make([]models.SearchResult, 0, len(namesakes))
	for _, namesake := range namesakes {
		sorted = append(sorted, namesake.result)
	}
	return sorted
}

// seasonEpisodes lists the known episodes of a season, false when the season
// is not known.
func seasonEpisodes(seasons []models.SeriesSeason, number int) ([]int, bool) {
	for _, season := range seasons {
		if season.Number == number {
			episodes := make([]int, 0, len(season.Episodes))
			for _, episode := range season.Episodes {
				episodes = append(episodes, episode.EpisodeNumber)
			}
			return episodes, true
		}
	}
	return nil, false
}

// mayRunOn reports whether a series may well have the episodes of a season,
// although the metadata provider does not list the latest yet.
func mayRunOn(seasons []models.SeriesSeason, number int, listed, episodes []int) bool {
	lastSeason := 0
	for _, season := range seasons {
		if len(season.Episodes) > 0 {
			lastSeason = max(lastSeason, season.Number)
		}
	}
	if number != lastSeason {
		return number == lastSeason+1
	}
	lastListed := 0
	if len(listed) > 0 {
		lastListed = slices.Max(listed)
	}
	return len(episodes) > 0 && slices.Max(episodes) <= lastListed+lateEpisodes
}

func (s *Service) seasonsOf(ctx context.Context, title models.Title, metadataCache *scanMetadataCache) ([]models.SeriesSeason, error) {
	metadataCache.mu.Lock()
	known, ok := metadataCache.seasons[title.ID]
	metadataCache.mu.Unlock()
	if ok {
		return known.seasons, known.err
	}
	details, err := s.metadata.SeriesDetails(ctx, models.SeriesDetailsQuery{TitleID: title.ID, Name: title.Name, Year: title.Year,
		IMDBID: title.IMDBID, TMDBID: title.TMDBID, TVDBID: title.TVDBID})
	if err == nil && details == nil {
		err = errors.New("no details")
	}
	if known.err = err; err == nil {
		known.seasons = details.Seasons
	}
	metadataCache.mu.Lock()
	defer metadataCache.mu.Unlock()
	if metadataCache.seasons == nil {
		metadataCache.seasons = make(map[string]seriesSeasons)
	}
	metadataCache.seasons[title.ID] = known
	return known.seasons, known.err
}

// noteSeasonFiles tells each file which episodes of its season lie with it: in
// its folder or, when every episode has a folder of its own, next to that.
func noteSeasonFiles(detectedByPath map[string]detectedTitle) {
	type seasonFolder struct {
		folder, title string
		year, season  int
	}
	keyOf := func(folder string, detected detectedTitle) seasonFolder {
		return seasonFolder{folder, normalizeName(detected.title), detected.year, detected.season}
	}
	within := make(map[seasonFolder][]int)
	add := func(key seasonFolder, episode int) {
		if !slices.Contains(within[key], episode) {
			within[key] = append(within[key], episode)
		}
	}
	for path, detected := range detectedByPath {
		if detected.season > 0 && detected.episode > 0 {
			add(keyOf(filepath.Dir(path), detected), detected.episode)
		}
	}
	beside := make(map[seasonFolder][]int)
	for key, episodes := range within {
		key.folder = filepath.Dir(key.folder)
		if len(episodes) == 1 && !slices.Contains(beside[key], episodes[0]) {
			beside[key] = append(beside[key], episodes[0])
		}
	}
	for path, detected := range detectedByPath {
		folder := filepath.Dir(path)
		detected.seasonFiles = within[keyOf(folder, detected)]
		if len(detected.seasonFiles) == 1 {
			detected.seasonFiles = beside[keyOf(filepath.Dir(folder), detected)]
		}
		detectedByPath[path] = detected
	}
}

// retryUnsureMatch looks an unchanged file up again that an earlier scan could
// not match for sure: the provider may have been offline, or know the title by
// now. A match is only ever replaced by one that was found, and what an admin
// matched or cleared stays.
func (s *Service) retryUnsureMatch(ctx context.Context, library models.LocalMediaLibrary, detected detectedTitle, metadataCache *scanMetadataCache, item *models.LocalMediaItem) {
	if s.metadata == nil || library.Type == models.LocalMediaLibraryTypeOther || detected.title == "" ||
		chosenByHand(*item) || item.MatchStatus == models.LocalMediaMatchStatusMatched {
		return
	}
	if s.matchTryWaits(library.ID, item.ID, metadataCache) {
		return
	}
	match := s.matchMetadata(ctx, library.Type, detected, metadataCache)
	s.noteMatchTried(library.ID, item.ID, match)
	metadataCache.noteTry(item.ID, match.incomplete)
	if match.status == models.LocalMediaMatchStatusUnmatched || (match.status == item.MatchStatus && match.titleID == item.MatchedTitleID) {
		return
	}
	log.Printf("[localmedia] matched on another try file=%q from=%q to=%q status=%s", item.RelativePath, item.MatchedTitleID, match.titleID, match.status)
	applyMatch(item, match)
}

// matchTryWaits reports whether an unsure match is not looked up again yet.
func (s *Service) matchTryWaits(libraryID, itemID string, metadataCache *scanMetadataCache) bool {
	s.mu.Lock()
	wait := time.Now().Before(s.retryMatch[libraryID][itemID])
	s.mu.Unlock()
	return wait || s.triesFailed(libraryID, itemID, metadataCache)
}

// triesFailed reports whether this scan gave up on lookups, or an earlier one
// after that of the item had failed.
func (s *Service) triesFailed(libraryID, itemID string, metadataCache *scanMetadataCache) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(metadataCache.failedTries) >= maxFailedTries || slices.Contains(s.failedMatches[libraryID], itemID)
}

// noteTry counts the lookups that failed in a row.
func (c *scanMetadataCache) noteTry(itemID string, failed bool) {
	if !failed {
		c.failedTries = nil
	} else if !slices.Contains(c.failedTries, itemID) {
		c.failedTries = append(c.failedTries, itemID)
	}
}

// noteMatchTried keeps the next scans from looking an unsure match up again.
func (s *Service) noteMatchTried(libraryID, itemID string, match localMediaMatch) {
	if !match.incomplete && match.status != models.LocalMediaMatchStatusMatched {
		s.retryMatchAfter(libraryID, itemID, matchRetryInterval)
	}
}

func (s *Service) retryMatchAfter(libraryID, itemID string, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retryMatch == nil {
		s.retryMatch = make(map[string]map[string]time.Time)
	}
	if s.retryMatch[libraryID] == nil {
		s.retryMatch[libraryID] = make(map[string]time.Time)
	}
	s.retryMatch[libraryID][itemID] = time.Now().Add(wait)
}

// noteFailedTries ends the lookups of a scan. After one that gave up, the next
// scans leave out the files that failed.
func (s *Service) noteFailedTries(libraryID string, metadataCache *scanMetadataCache) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(metadataCache.failedTries) < maxFailedTries {
		delete(s.failedMatches, libraryID)
		return
	}
	if s.failedMatches == nil {
		s.failedMatches = make(map[string][]string)
	}
	for _, itemID := range metadataCache.failedTries {
		if !slices.Contains(s.failedMatches[libraryID], itemID) {
			s.failedMatches[libraryID] = append(s.failedMatches[libraryID], itemID)
		}
	}
}

// forgetMatchTries lets the next scan look all unsure matches up again.
func (s *Service) forgetMatchTries(libraryID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.retryMatch, libraryID)
	delete(s.failedMatches, libraryID)
}

// dropDueRetries forgets the files that may be looked up again anyway, some of
// which are gone.
func (s *Service) dropDueRetries(libraryID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.retryMatch[libraryID], func(_ string, due time.Time) bool { return !time.Now().Before(due) })
}

// chosenByHand reports whether an admin matched an item or cleared its match.
func chosenByHand(item models.LocalMediaItem) bool {
	return item.MatchStatus == models.LocalMediaMatchStatusManual || item.MatchedMediaType == models.LocalMediaClearedMatch
}

// saveScannedItem stores what a scan found of a file. The match an admin chose
// or cleared since the scan read the item stays.
func (s *Service) saveScannedItem(ctx context.Context, item *models.LocalMediaItem, before models.LocalMediaItem, hadBefore bool) error {
	s.matchMu.Lock()
	defer s.matchMu.Unlock()
	if hadBefore {
		now, err := s.repo.GetItem(ctx, item.ID)
		if err != nil {
			return err
		}
		if now != nil && (now.MatchStatus != before.MatchStatus || now.MatchedTitleID != before.MatchedTitleID || now.MatchedMediaType != before.MatchedMediaType) {
			keepMatch(item, *now)
		}
	}
	return s.repo.UpsertItem(ctx, item)
}

func keepMatch(item *models.LocalMediaItem, from models.LocalMediaItem) {
	applyMatch(item, localMediaMatch{status: from.MatchStatus, confidence: from.Confidence, titleID: from.MatchedTitleID,
		mediaType: from.MatchedMediaType, name: from.MatchedName, year: from.MatchedYear, metadata: from.Metadata})
}

func applyMatch(item *models.LocalMediaItem, match localMediaMatch) {
	item.Confidence = match.confidence
	item.MatchStatus = match.status
	item.MatchedTitleID = match.titleID
	item.MatchedMediaType = match.mediaType
	item.MatchedName = match.name
	item.MatchedYear = match.year
	item.Metadata = match.metadata
}
