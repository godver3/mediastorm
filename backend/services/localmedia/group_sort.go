package localmedia

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"novastream/models"
)

func updateLocalMediaGroupSummary(group *models.LocalMediaItemGroup, item models.LocalMediaItem) {
	if group.Title == "" {
		group.Title = localMediaResolvedTitle(item)
	}
	if group.Overview == "" && item.Metadata != nil && strings.TrimSpace(item.Metadata.Overview) != "" {
		group.Overview = strings.TrimSpace(item.Metadata.Overview)
	}
	if group.Certification == "" && item.Metadata != nil && strings.TrimSpace(item.Metadata.Certification) != "" {
		group.Certification = strings.TrimSpace(item.Metadata.Certification)
	}
	if group.Year == 0 {
		group.Year = localMediaResolvedYear(item)
	}
	if item.Metadata != nil {
		if group.TMDBID == 0 && item.Metadata.TMDBID > 0 {
			group.TMDBID = item.Metadata.TMDBID
		}
		if group.TVDBID == 0 && item.Metadata.TVDBID > 0 {
			group.TVDBID = item.Metadata.TVDBID
		}
		if group.IMDBID == "" && strings.TrimSpace(item.Metadata.IMDBID) != "" {
			group.IMDBID = strings.TrimSpace(item.Metadata.IMDBID)
		}
	}
	if group.Poster == nil && item.Metadata != nil && item.Metadata.Poster != nil {
		group.Poster = item.Metadata.Poster
	}
	if group.TextPoster == nil && item.Metadata != nil && item.Metadata.TextPoster != nil {
		group.TextPoster = item.Metadata.TextPoster
	}
	if group.Backdrop == nil && item.Metadata != nil && item.Metadata.Backdrop != nil {
		group.Backdrop = item.Metadata.Backdrop
	}
	if group.TextBackdrop == nil && item.Metadata != nil && item.Metadata.TextBackdrop != nil {
		group.TextBackdrop = item.Metadata.TextBackdrop
	}
	if group.MatchStatus == "" || localMediaMatchStatusRank(item.MatchStatus) > localMediaMatchStatusRank(group.MatchStatus) {
		group.MatchStatus = item.MatchStatus
	}
	if item.IsMissing {
		group.MissingCount++
	}
	group.TotalSizeBytes += item.SizeBytes
	if group.ConfidenceMin == 0 || item.Confidence < group.ConfidenceMin {
		group.ConfidenceMin = item.Confidence
	}
	if item.Confidence > group.ConfidenceMax {
		group.ConfidenceMax = item.Confidence
	}
	group.LatestModifiedAt = latestTimePtr(group.LatestModifiedAt, item.ModifiedAt)
	group.LatestUpdatedAt = latestTimePtr(group.LatestUpdatedAt, &item.UpdatedAt)
	group.LatestCreatedAt = latestTimePtr(group.LatestCreatedAt, &item.CreatedAt)
}

func updateLocalMediaSeasonSummary(season *models.LocalMediaSeasonGroup, item models.LocalMediaItem) {
	if season.MatchStatus == "" || localMediaMatchStatusRank(item.MatchStatus) > localMediaMatchStatusRank(season.MatchStatus) {
		season.MatchStatus = item.MatchStatus
	}
	if item.IsMissing {
		season.MissingCount++
	}
	season.TotalSizeBytes += item.SizeBytes
	if season.ConfidenceMin == 0 || item.Confidence < season.ConfidenceMin {
		season.ConfidenceMin = item.Confidence
	}
	if item.Confidence > season.ConfidenceMax {
		season.ConfidenceMax = item.Confidence
	}
	season.LatestModifiedAt = latestTimePtr(season.LatestModifiedAt, item.ModifiedAt)
	season.LatestUpdatedAt = latestTimePtr(season.LatestUpdatedAt, &item.UpdatedAt)
}

func updateLocalMediaEpisodeSummary(episode *models.LocalMediaEpisodeGroup, item models.LocalMediaItem) {
	if episode.EpisodeTitle == "" && strings.TrimSpace(item.EpisodeTitle) != "" {
		episode.EpisodeTitle = strings.TrimSpace(item.EpisodeTitle)
	}
	if episode.EpisodeOverview == "" && strings.TrimSpace(item.EpisodeOverview) != "" {
		episode.EpisodeOverview = strings.TrimSpace(item.EpisodeOverview)
	}
	if episode.EpisodeImage == nil && item.EpisodeImage != nil {
		episode.EpisodeImage = item.EpisodeImage
	}
	if episode.MatchStatus == "" || localMediaMatchStatusRank(item.MatchStatus) > localMediaMatchStatusRank(episode.MatchStatus) {
		episode.MatchStatus = item.MatchStatus
	}
	if item.IsMissing {
		episode.MissingCount++
	}
	episode.TotalSizeBytes += item.SizeBytes
	if episode.ConfidenceMin == 0 || item.Confidence < episode.ConfidenceMin {
		episode.ConfidenceMin = item.Confidence
	}
	if item.Confidence > episode.ConfidenceMax {
		episode.ConfidenceMax = item.Confidence
	}
	episode.LatestModifiedAt = latestTimePtr(episode.LatestModifiedAt, item.ModifiedAt)
	episode.LatestUpdatedAt = latestTimePtr(episode.LatestUpdatedAt, &item.UpdatedAt)
}

func sortLocalMediaGroups(groups []models.LocalMediaItemGroup, sortBy, dir string) {
	desc := dir != "asc"
	sort.SliceStable(groups, func(i, j int) bool {
		a := groups[i]
		b := groups[j]
		order := compareLocalMediaGroups(a, b, sortBy)
		if order == 0 {
			order = strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
		}
		if order == 0 {
			order = strings.Compare(a.ID, b.ID)
		}
		if desc {
			return order > 0
		}
		return order < 0
	})
}

func compareLocalMediaGroups(a, b models.LocalMediaItemGroup, sortBy string) int {
	switch sortBy {
	case "name":
		return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	case "confidence":
		return compareFloat64(a.ConfidenceMax, b.ConfidenceMax)
	case "year":
		return cmp.Compare(a.Year, b.Year)
	case "size":
		return cmp.Compare(a.TotalSizeBytes, b.TotalSizeBytes)
	case "modified":
		return compareTimePtr(a.LatestModifiedAt, b.LatestModifiedAt)
	case "status":
		return cmp.Compare(localMediaMatchStatusRank(a.MatchStatus), localMediaMatchStatusRank(b.MatchStatus))
	case "updated":
		return compareTimePtr(a.LatestUpdatedAt, b.LatestUpdatedAt)
	default: // "created" and unknown values
		return compareTimePtr(a.LatestCreatedAt, b.LatestCreatedAt)
	}
}

func sortLocalMediaItems(items []models.LocalMediaItem, mode, dir string) {
	desc := dir == "desc"
	sort.SliceStable(items, func(i, j int) bool {
		a := items[i]
		b := items[j]
		order := 0
		switch mode {
		case "episode":
			order = cmp.Compare(a.SeasonNumber, b.SeasonNumber)
			if order == 0 {
				order = cmp.Compare(a.EpisodeNumber, b.EpisodeNumber)
			}
		case "quality":
			order = cmp.Compare(localMediaQualityScore(a), localMediaQualityScore(b))
		}
		if order == 0 {
			order = strings.Compare(strings.ToLower(a.RelativePath), strings.ToLower(b.RelativePath))
		}
		if order == 0 {
			order = strings.Compare(a.ID, b.ID)
		}
		if desc {
			return order > 0
		}
		return order < 0
	})
}

func localMediaResolvedTitleID(item models.LocalMediaItem) string {
	if strings.TrimSpace(item.MatchedTitleID) != "" {
		return strings.TrimSpace(item.MatchedTitleID)
	}
	if item.Metadata != nil && strings.TrimSpace(item.Metadata.ID) != "" {
		return strings.TrimSpace(item.Metadata.ID)
	}
	return ""
}

func localMediaResolvedTitle(item models.LocalMediaItem) string {
	if item.Metadata != nil && strings.TrimSpace(item.Metadata.Name) != "" {
		return strings.TrimSpace(item.Metadata.Name)
	}
	if strings.TrimSpace(item.MatchedName) != "" {
		return strings.TrimSpace(item.MatchedName)
	}
	if strings.TrimSpace(item.DetectedTitle) != "" {
		return strings.TrimSpace(item.DetectedTitle)
	}
	return strings.TrimSpace(item.FileName)
}

func localMediaResolvedYear(item models.LocalMediaItem) int {
	if item.Metadata != nil && item.Metadata.Year > 0 {
		return item.Metadata.Year
	}
	if item.MatchedYear > 0 {
		return item.MatchedYear
	}
	return item.DetectedYear
}

func normalizeLocalMediaGroupText(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	replacer := strings.NewReplacer(".", " ", "_", " ", "-", " ", "/", " ")
	value = replacer.Replace(value)
	return strings.Join(strings.Fields(value), " ")
}

func localMediaMatchStatusRank(status models.LocalMediaMatchStatus) int {
	switch status {
	case models.LocalMediaMatchStatusUnmatched:
		return 4
	case models.LocalMediaMatchStatusLowConfidence:
		return 3
	case models.LocalMediaMatchStatusManual:
		return 2
	case models.LocalMediaMatchStatusMatched:
		return 1
	default:
		return 0
	}
}

func localMediaEpisodeGroupKey(item models.LocalMediaItem) string {
	if item.EpisodeNumber > 0 {
		return fmt.Sprintf("%03d", item.EpisodeNumber)
	}
	if strings.TrimSpace(item.EpisodeTitle) != "" {
		return "title:" + normalizeLocalMediaGroupText(item.EpisodeTitle)
	}
	return "file:" + item.ID
}

func localMediaQualityScore(item models.LocalMediaItem) int {
	score := 0
	if item.Probe != nil {
		score += item.Probe.Width * item.Probe.Height
		if item.Probe.HDRFormat != "" {
			score += 10000000
		}
		if item.Probe.VideoCodec != "" {
			score += len(item.Probe.VideoCodec)
		}
	}
	score += int(item.SizeBytes / (1024 * 1024))
	if IsNZBFile(item.FilePath) {
		score -= 1 << 30 // after every video file, as in PickLibraryCopy
	}
	return score
}

func latestTimePtr(current, candidate *time.Time) *time.Time {
	if candidate == nil {
		return current
	}
	if current == nil || candidate.After(*current) {
		value := *candidate
		return &value
	}
	return current
}

func compareFloat64(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func compareTimePtr(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	case a.Before(*b):
		return -1
	case a.After(*b):
		return 1
	default:
		return 0
	}
}

func sortLocalMediaEpisodeGroups(groups []models.LocalMediaEpisodeGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		a := groups[i]
		b := groups[j]
		order := cmp.Compare(a.EpisodeNumber, b.EpisodeNumber)
		if order == 0 {
			order = strings.Compare(strings.ToLower(a.EpisodeTitle), strings.ToLower(b.EpisodeTitle))
		}
		if order == 0 {
			order = strings.Compare(a.ID, b.ID)
		}
		return order < 0
	})
}

func (s *Service) enrichEpisodeMetadata(ctx context.Context, items []models.LocalMediaItem) {
	if s.metadata == nil || len(items) == 0 {
		return
	}

	type seriesKey struct {
		id string
	}
	type episodeInfo struct {
		title    string
		overview string
		image    *models.Image
	}

	seriesItems := make(map[seriesKey][]*models.LocalMediaItem)
	for i := range items {
		item := &items[i]
		if item.LibraryType != models.LocalMediaLibraryTypeShow || item.SeasonNumber <= 0 || item.EpisodeNumber <= 0 {
			continue
		}
		item.EpisodeNumberEnd = episodeNumberEnd(*item) // from the name, with or without details
		item.LaterEpisodes = nil
		for n := item.EpisodeNumber + 1; n <= item.EpisodeNumberEnd; n++ {
			item.LaterEpisodes = append(item.LaterEpisodes, models.LocalMediaEpisode{EpisodeNumber: n})
		}
		keyID := localMediaResolvedTitleID(*item)
		if keyID == "" && item.Metadata == nil && strings.TrimSpace(item.MatchedName) == "" && strings.TrimSpace(item.DetectedTitle) == "" {
			continue
		}
		seriesItems[seriesKey{id: fmt.Sprintf("%s|%s|%d", keyID, localMediaResolvedTitle(*item), localMediaResolvedYear(*item))}] = append(seriesItems[seriesKey{id: fmt.Sprintf("%s|%s|%d", keyID, localMediaResolvedTitle(*item), localMediaResolvedYear(*item))}], item)
	}

	for _, groupedItems := range seriesItems {
		if len(groupedItems) == 0 {
			continue
		}
		seed := groupedItems[0]
		query := models.SeriesDetailsQuery{
			TitleID: localMediaResolvedTitleID(*seed),
			Name:    localMediaResolvedTitle(*seed),
			Year:    localMediaResolvedYear(*seed),
		}
		if seed.Metadata != nil {
			query.IMDBID = seed.Metadata.IMDBID
			query.TMDBID = seed.Metadata.TMDBID
			query.TVDBID = seed.Metadata.TVDBID
		}
		details, err := s.metadata.SeriesDetails(ctx, query)
		if err != nil || details == nil {
			continue
		}
		episodeMap := make(map[string]episodeInfo)
		for _, season := range details.Seasons {
			for _, episode := range season.Episodes {
				episodeMap[fmt.Sprintf("%d:%d", season.Number, episode.EpisodeNumber)] = episodeInfo{
					title:    strings.TrimSpace(episode.Name),
					overview: strings.TrimSpace(episode.Overview),
					image:    episode.Image,
				}
			}
		}
		for _, item := range groupedItems {
			if info, ok := episodeMap[fmt.Sprintf("%d:%d", item.SeasonNumber, item.EpisodeNumber)]; ok {
				item.EpisodeTitle = info.title
				item.EpisodeOverview = info.overview
				item.EpisodeImage = info.image
			}
			for i := range item.LaterEpisodes {
				later := &item.LaterEpisodes[i]
				if info, ok := episodeMap[fmt.Sprintf("%d:%d", item.SeasonNumber, later.EpisodeNumber)]; ok {
					later.EpisodeTitle, later.EpisodeOverview, later.EpisodeImage = info.title, info.overview, info.image
				}
			}
		}
	}
}

func (s *Service) GetItem(ctx context.Context, itemID string) (*models.LocalMediaItem, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, ErrItemNotFound
	}

	item, err := s.repo.GetItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrItemNotFound
	}
	if item.IsMissing {
		return nil, ErrItemNotFound
	}

	library, err := s.repo.GetLibrary(ctx, item.LibraryID)
	if err != nil {
		return nil, err
	}
	if library == nil {
		return nil, ErrLibraryNotFound
	}

	cleanFilePath := filepath.Clean(strings.TrimSpace(item.FilePath))
	if cleanFilePath == "" || cleanFilePath == "." {
		return nil, ErrItemNotFound
	}
	if !pathWithinLibraryRoots(*library, cleanFilePath) {
		return nil, fmt.Errorf("local media item path escaped library root")
	}
	if _, err := os.Stat(cleanFilePath); err != nil {
		if os.IsNotExist(err) {
			return nil, ErrItemNotFound
		}
		return nil, err
	}

	copy := *item
	copy.FilePath = cleanFilePath
	hydrateLocalMediaItemExternalIDs(&copy)
	return &copy, nil
}
