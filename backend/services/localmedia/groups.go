package localmedia

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"novastream/models"
	"novastream/services/kids"
)

func (s *Service) ListGroups(ctx context.Context, libraryID string, query models.LocalMediaItemListQuery) (*models.LocalMediaGroupListResult, error) {
	query.Filter = strings.TrimSpace(query.Filter)
	switch query.Filter {
	case "", "all", string(models.LocalMediaMatchStatusMatched), string(models.LocalMediaMatchStatusLowConfidence), string(models.LocalMediaMatchStatusUnmatched), string(models.LocalMediaMatchStatusManual):
	default:
		query.Filter = "all"
	}

	query.Sort = strings.TrimSpace(query.Sort)
	switch query.Sort {
	case "", "created", "updated", "name", "confidence", "year", "size", "modified", "status":
	default:
		query.Sort = "updated"
	}

	query.Dir = strings.TrimSpace(query.Dir)
	if query.Dir != "asc" && query.Dir != "desc" {
		query.Dir = "desc"
	}

	if query.Limit <= 0 || query.Limit > 200 {
		query.Limit = 50
	}
	if query.Offset < 0 {
		query.Offset = 0
	}

	items, err := s.repo.ListAllItemsByLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	result := &models.LocalMediaItemListResult{Items: items}
	hydrateLocalMediaItemResultExternalIDs(result)

	filtered := make([]models.LocalMediaItem, 0, len(result.Items))
	for _, item := range result.Items {
		if !query.IncludeMissing && item.IsMissing {
			continue
		}
		if localMediaItemMatchesQuery(item, query.Filter, query.Query) {
			filtered = append(filtered, item)
		}
	}

	groups := buildLocalMediaGroups(filtered)
	groups = kids.FilterLibraryGroupsByRatings(groups, query.MaxMovieRating, query.MaxTVRating)
	groups = filterLocalMediaGroupsByMediaType(groups, query.MediaType)
	alphabetBuckets := localMediaAlphabetBuckets(groups)
	groups = filterLocalMediaGroupsByAlphabet(groups, query.Alphabet)
	sortLocalMediaGroups(groups, query.Sort, query.Dir)

	total := len(groups)
	start := min(query.Offset, total)
	end := min(start+query.Limit, total)
	var pageGroups []models.LocalMediaItemGroup
	if start < end {
		pageGroups = groups[start:end]
	} else {
		pageGroups = []models.LocalMediaItemGroup{}
	}

	if query.IncludeCards {
		return &models.LocalMediaGroupListResult{
			Groups:          trimLocalMediaGroupsToCards(pageGroups),
			Total:           total,
			Limit:           query.Limit,
			Offset:          query.Offset,
			AlphabetBuckets: alphabetBuckets,
		}, nil
	}

	// Enrich only items in the current page so we don't make TMDB/TVDB calls
	// for the entire library on every request.
	pageItems := collectItemsFromGroups(pageGroups)
	s.enrichEpisodeMetadata(ctx, pageItems)
	pageGroups = buildLocalMediaGroups(pageItems)

	return &models.LocalMediaGroupListResult{
		Groups:          pageGroups,
		Total:           total,
		Limit:           query.Limit,
		Offset:          query.Offset,
		AlphabetBuckets: alphabetBuckets,
	}, nil
}

func filterLocalMediaGroupsByAlphabet(groups []models.LocalMediaItemGroup, alphabet string) []models.LocalMediaItemGroup {
	alphabet = strings.ToUpper(strings.TrimSpace(alphabet))
	if alphabet == "" {
		return groups
	}
	filtered := groups[:0]
	for _, group := range groups {
		if localMediaAlphabetBucket(group.Title) == alphabet {
			filtered = append(filtered, group)
		}
	}
	return filtered
}

func localMediaAlphabetBuckets(groups []models.LocalMediaItemGroup) []string {
	set := make(map[string]struct{})
	for _, group := range groups {
		set[localMediaAlphabetBucket(group.Title)] = struct{}{}
	}
	buckets := make([]string, 0, len(set))
	for bucket := range set {
		buckets = append(buckets, bucket)
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i] == "#" {
			return true
		}
		if buckets[j] == "#" {
			return false
		}
		return buckets[i] < buckets[j]
	})
	return buckets
}

func localMediaAlphabetBucket(name string) string {
	name = strings.ToUpper(strings.TrimSpace(name))
	for _, article := range []string{"THE ", "AN ", "A "} {
		if strings.HasPrefix(name, article) {
			name = strings.TrimSpace(name[len(article):])
			break
		}
	}
	if name == "" || name[0] < 'A' || name[0] > 'Z' {
		return "#"
	}
	return name[:1]
}

func filterLocalMediaGroupsByMediaType(groups []models.LocalMediaItemGroup, mediaType string) []models.LocalMediaItemGroup {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || mediaType == "all" {
		return groups
	}
	want := models.LocalMediaLibraryTypeMovie
	if mediaType == "series" || mediaType == "tv" || mediaType == "show" {
		want = models.LocalMediaLibraryTypeShow
	}
	filtered := groups[:0]
	for _, group := range groups {
		if group.LibraryType == want {
			filtered = append(filtered, group)
		}
	}
	return filtered
}

func trimLocalMediaGroupsToCards(groups []models.LocalMediaItemGroup) []models.LocalMediaItemGroup {
	trimmed := make([]models.LocalMediaItemGroup, len(groups))
	for i, group := range groups {
		group.Items = nil
		group.Seasons = nil
		trimmed[i] = group
	}
	return trimmed
}

type localMediaGroupAccumulator struct {
	group   models.LocalMediaItemGroup
	seasons map[int]*localMediaSeasonAccumulator
}

type localMediaSeasonAccumulator struct {
	season   models.LocalMediaSeasonGroup
	episodes map[string]*localMediaEpisodeAccumulator
}

type localMediaEpisodeAccumulator struct {
	episode models.LocalMediaEpisodeGroup
}

func localMediaItemMatchesQuery(item models.LocalMediaItem, filter, rawQuery string) bool {
	if filter != "" && filter != "all" && string(item.MatchStatus) != filter {
		return false
	}
	query := strings.ToLower(strings.TrimSpace(rawQuery))
	if query == "" {
		return true
	}
	metaName := ""
	if item.Metadata != nil {
		metaName = item.Metadata.Name
	}
	fields := []string{
		item.RelativePath,
		item.FileName,
		item.DetectedTitle,
		item.MatchedName,
		metaName,
	}
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), query) {
			return true
		}
	}
	return false
}

func localMediaItemMatchesLookup(item models.LocalMediaItem, query models.LocalMediaMatchQuery) bool {
	if item.MatchStatus == models.LocalMediaMatchStatusUnmatched {
		return false
	}

	queryTitleID := strings.TrimSpace(query.TitleID)
	if queryTitleID != "" && strings.EqualFold(localMediaResolvedTitleID(item), queryTitleID) {
		return true
	}

	queryIMDB := strings.ToLower(strings.TrimSpace(query.IMDBID))
	queryTMDB := strings.TrimSpace(query.TMDBID)
	queryTVDB := strings.TrimSpace(query.TVDBID)
	if item.ExternalIDs != nil {
		if queryIMDB != "" && strings.EqualFold(strings.TrimSpace(item.ExternalIDs.IMDB), queryIMDB) {
			return true
		}
		if queryTMDB != "" && strings.TrimSpace(item.ExternalIDs.TMDB) == queryTMDB {
			return true
		}
		if queryTVDB != "" && strings.TrimSpace(item.ExternalIDs.TVDB) == queryTVDB {
			return true
		}
	}

	if queryTitleID != "" || queryIMDB != "" || queryTMDB != "" || queryTVDB != "" {
		return false
	}

	queryTitle := normalizeLocalMediaGroupText(query.Title)
	if queryTitle == "" {
		return false
	}
	itemTitle := normalizeLocalMediaGroupText(localMediaResolvedTitle(item))
	if itemTitle != queryTitle {
		return false
	}

	if query.Year > 0 {
		itemYear := localMediaResolvedYear(item)
		return itemYear == 0 || itemYear == query.Year
	}

	return true
}

func normalizeLookupLibraryType(mediaType string) models.LocalMediaLibraryType {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie":
		return models.LocalMediaLibraryTypeMovie
	case "series", "show", "tv":
		return models.LocalMediaLibraryTypeShow
	default:
		return ""
	}
}

func buildLocalMediaGroups(items []models.LocalMediaItem) []models.LocalMediaItemGroup {
	acc := make(map[string]*localMediaGroupAccumulator)
	order := make([]string, 0)

	for _, item := range items {
		key, groupType := localMediaGroupKey(item)
		entry, ok := acc[key]
		if !ok {
			entry = &localMediaGroupAccumulator{
				group: models.LocalMediaItemGroup{
					ID:          key,
					GroupType:   groupType,
					LibraryType: item.LibraryType,
				},
				seasons: make(map[int]*localMediaSeasonAccumulator),
			}
			acc[key] = entry
			order = append(order, key)
		}
		updateLocalMediaGroupSummary(&entry.group, item)
		if item.LibraryType == models.LocalMediaLibraryTypeShow {
			item.EpisodeNumberEnd = episodeNumberEnd(item)
			seasonNumber := item.SeasonNumber
			seasonEntry, ok := entry.seasons[seasonNumber]
			if !ok {
				seasonEntry = &localMediaSeasonAccumulator{
					season: models.LocalMediaSeasonGroup{
						ID:           fmt.Sprintf("%s:season:%d", key, seasonNumber),
						SeasonNumber: seasonNumber,
					},
					episodes: make(map[string]*localMediaEpisodeAccumulator),
				}
				entry.seasons[seasonNumber] = seasonEntry
			}
			updateLocalMediaSeasonSummary(&seasonEntry.season, item)
			episodeKey := localMediaEpisodeGroupKey(item)
			episodeEntry, ok := seasonEntry.episodes[episodeKey]
			if !ok {
				episodeEntry = &localMediaEpisodeAccumulator{
					episode: models.LocalMediaEpisodeGroup{
						ID:              fmt.Sprintf("%s:episode:%s", seasonEntry.season.ID, episodeKey),
						EpisodeNumber:   item.EpisodeNumber,
						EpisodeTitle:    strings.TrimSpace(item.EpisodeTitle),
						EpisodeOverview: strings.TrimSpace(item.EpisodeOverview),
						EpisodeImage:    item.EpisodeImage,
					},
				}
				seasonEntry.episodes[episodeKey] = episodeEntry
			}
			updateLocalMediaEpisodeSummary(&episodeEntry.episode, item)
			episodeEntry.episode.Items = append(episodeEntry.episode.Items, item)
			continue
		}
		entry.group.Items = append(entry.group.Items, item)
	}

	groups := make([]models.LocalMediaItemGroup, 0, len(order))
	for _, key := range order {
		entry := acc[key]
		group := entry.group
		if group.LibraryType == models.LocalMediaLibraryTypeShow {
			seasonNumbers := make([]int, 0, len(entry.seasons))
			for seasonNumber := range entry.seasons {
				seasonNumbers = append(seasonNumbers, seasonNumber)
			}
			sort.Ints(seasonNumbers)
			seasons := make([]models.LocalMediaSeasonGroup, 0, len(seasonNumbers))
			for _, seasonNumber := range seasonNumbers {
				season := entry.seasons[seasonNumber].season
				episodeKeys := make([]string, 0, len(entry.seasons[seasonNumber].episodes))
				for episodeKey := range entry.seasons[seasonNumber].episodes {
					episodeKeys = append(episodeKeys, episodeKey)
				}
				sort.Strings(episodeKeys)
				episodes := make([]models.LocalMediaEpisodeGroup, 0, len(episodeKeys))
				season.ItemCount = 0
				for _, episodeKey := range episodeKeys {
					episode := entry.seasons[seasonNumber].episodes[episodeKey].episode
					sortLocalMediaItems(episode.Items, "quality", "desc")
					episode.ItemCount = len(episode.Items)
					season.ItemCount += episode.ItemCount
					episodes = append(episodes, episode)
				}
				sortLocalMediaEpisodeGroups(episodes)
				season.Episodes = episodes
				seasons = append(seasons, season)
			}
			group.Seasons = seasons
			group.ItemCount = 0
			for _, season := range seasons {
				group.ItemCount += season.ItemCount
			}
		} else {
			sortLocalMediaItems(group.Items, "quality", "desc")
			group.ItemCount = len(group.Items)
		}
		groups = append(groups, group)
	}
	return groups
}

// collectItemsFromGroups flattens all items out of a slice of built groups.
func collectItemsFromGroups(groups []models.LocalMediaItemGroup) []models.LocalMediaItem {
	var items []models.LocalMediaItem
	for _, group := range groups {
		if group.LibraryType == models.LocalMediaLibraryTypeShow {
			for _, season := range group.Seasons {
				for _, episode := range season.Episodes {
					items = append(items, episode.Items...)
				}
			}
		} else {
			items = append(items, group.Items...)
		}
	}
	return items
}

func localMediaGroupKey(item models.LocalMediaItem) (string, string) {
	switch item.LibraryType {
	case models.LocalMediaLibraryTypeShow:
		if id := localMediaResolvedTitleID(item); id != "" {
			return "series:" + id, "show"
		}
		return fmt.Sprintf("series:%s:%d", normalizeLocalMediaGroupText(localMediaResolvedTitle(item)), localMediaResolvedYear(item)), "show"
	case models.LocalMediaLibraryTypeMovie:
		if id := localMediaResolvedTitleID(item); id != "" {
			return "movie:" + id, "title"
		}
		return fmt.Sprintf("movie:%s:%d", normalizeLocalMediaGroupText(localMediaResolvedTitle(item)), localMediaResolvedYear(item)), "title"
	default:
		return "file:" + item.ID, "file"
	}
}
