package remotemedia

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"novastream/models"
	"novastream/services/jellyfin"
	"novastream/services/kids"
	"novastream/services/plex"
)

func normalizeJellyfin(library *models.RemoteMediaLibrary, source []jellyfin.JellyfinItem) []models.RemoteMediaItem {
	now := time.Now().UTC()
	result := []models.RemoteMediaItem{}
	for _, item := range source {
		createdAt := now
		if item.DateCreated != nil && !item.DateCreated.IsZero() {
			createdAt = item.DateCreated.UTC()
		}
		groupKey := item.ID
		title := item.Name
		episodeTitle := ""
		if item.Type == "Episode" {
			groupKey = item.SeriesID
			title = item.SeriesName
			episodeTitle = item.Name
		}
		exts := &models.LocalMediaExternalIDs{IMDB: item.ProviderIDs["imdb"], TMDB: item.ProviderIDs["tmdb"], TVDB: item.ProviderIDs["tvdb"]}
		sources := item.MediaSources
		if len(sources) == 0 {
			sources = []jellyfin.JellyfinMediaSource{{ID: item.ID, Name: item.Name}}
		}
		for _, media := range sources {
			durationTicks := media.RunTimeTicks
			if durationTicks <= 0 {
				durationTicks = item.RunTimeTicks
			}
			v := models.RemoteMediaItem{ID: stableItemID(library.ID, item.ID, media.ID), ExternalItemID: item.ID, ExternalMediaID: media.ID, GroupKey: groupKey,
				LibraryType: library.Type, Title: title, Year: item.Year, Overview: item.Overview, Certification: item.OfficialRating,
				SeasonNumber: item.SeasonNum, EpisodeNumber: item.EpisodeNum, EpisodeTitle: episodeTitle, ExternalIDs: exts,
				FileName: filepath.Base(media.Path), Container: media.Container, DurationSeconds: float64(durationTicks) / 10_000_000, SizeBytes: media.Size, CreatedAt: createdAt, UpdatedAt: now,
				ProviderData: map[string]string{"itemId": item.ID, "mediaSourceId": media.ID}}
			for _, stream := range media.MediaStreams {
				if stream.Type == "Video" {
					v.VideoCodec = stream.Codec
					v.Width = stream.Width
					v.Height = stream.Height
					v.HDRFormat = stream.VideoRange
				}
				if stream.Type == "Audio" && v.AudioCodec == "" {
					v.AudioCodec = stream.Codec
				}
			}
			v.VersionLabel = versionLabel(v.Height, v.VideoCodec, v.HDRFormat, media.Name)
			v.StreamPath = "jellyfinmedia:" + v.ID
			result = append(result, v)
		}
	}
	return result
}

func normalizePlex(library *models.RemoteMediaLibrary, source []plex.PlexLibraryItem) []models.RemoteMediaItem {
	now := time.Now().UTC()
	result := []models.RemoteMediaItem{}
	for _, item := range source {
		createdAt := now
		if item.AddedAt > 0 {
			createdAt = time.Unix(item.AddedAt, 0).UTC()
		}
		groupKey := item.RatingKey
		title := item.Title
		episodeTitle := ""
		posterPath := item.Thumb
		backdropPath := item.Art
		if item.Type == "episode" {
			groupKey = item.GrandparentRatingKey
			title = item.GrandparentTitle
			episodeTitle = item.Title
			posterPath = item.GrandparentThumb
			backdropPath = item.GrandparentArt
		}
		guids := item.Guid
		year := item.Year
		if item.Type == "episode" {
			if len(item.GrandparentGuid) > 0 {
				guids = item.GrandparentGuid
			}
			if item.GrandparentYear > 0 {
				year = item.GrandparentYear
			}
		}
		exts := plexExternalIDs(guids)
		for _, media := range item.Media {
			for _, part := range media.Part {
				externalMediaID := strconv.FormatInt(part.ID, 10)
				v := models.RemoteMediaItem{ID: stableItemID(library.ID, item.RatingKey, externalMediaID), ExternalItemID: item.RatingKey, ExternalMediaID: externalMediaID, GroupKey: groupKey,
					LibraryType: library.Type, Title: title, Year: year, Overview: item.Summary, Certification: item.ContentRating,
					SeasonNumber: item.ParentIndex, EpisodeNumber: item.Index, EpisodeTitle: episodeTitle, ExternalIDs: exts,
					FileName: filepath.Base(part.File), Container: part.Container, VideoCodec: media.VideoCodec, AudioCodec: media.AudioCodec,
					Width: media.Width, Height: media.Height, HDRFormat: media.VideoDynamicRange, DurationSeconds: float64(item.Duration) / 1000, SizeBytes: part.Size, CreatedAt: createdAt, UpdatedAt: now,
					ProviderData: map[string]string{"partKey": part.Key, "posterPath": posterPath, "backdropPath": backdropPath}}
				v.VersionLabel = versionLabel(v.Height, v.VideoCodec, v.HDRFormat, media.VideoResolution)
				v.StreamPath = "plexmedia:" + v.ID
				result = append(result, v)
			}
		}
	}
	return result
}

func plexExternalIDs(guids []plex.PlexGuid) *models.LocalMediaExternalIDs {
	v := &models.LocalMediaExternalIDs{}
	for _, guid := range guids {
		parts := strings.SplitN(guid.ID, "://", 2)
		if len(parts) != 2 {
			continue
		}
		switch strings.ToLower(parts[0]) {
		case "imdb":
			v.IMDB = parts[1]
		case "tmdb":
			v.TMDB = parts[1]
		case "tvdb":
			v.TVDB = parts[1]
		}
	}
	return v
}

func versionLabel(height int, codec, hdr, fallback string) string {
	bits := []string{}
	if height > 0 {
		bits = append(bits, fmt.Sprintf("%dp", height))
	}
	if codec != "" {
		bits = append(bits, strings.ToUpper(codec))
	}
	if hdr != "" && !strings.EqualFold(hdr, "SDR") {
		bits = append(bits, strings.ToUpper(hdr))
	}
	if len(bits) == 0 {
		bits = append(bits, strings.TrimSpace(fallback))
	}
	return strings.Join(bits, " · ")
}

func stableItemID(libraryID, externalItemID, externalMediaID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(libraryID+"\x00"+externalItemID+"\x00"+externalMediaID)).String()
}

func (s *Service) ListGroups(ctx context.Context, libraryID string, query models.LocalMediaItemListQuery) (*models.LocalMediaGroupListResult, error) {
	library, err := s.repo.GetLibrary(ctx, libraryID)
	if err != nil || library == nil {
		return nil, ErrNotFound
	}
	items, err := s.repo.ListItems(ctx, libraryID, query.IncludeMissing)
	if err != nil {
		return nil, err
	}
	groups := groupItems(library, items, query.IncludeCards)
	// Kids profile rating caps, as local libraries apply them: before paging, so
	// totals and alphabet buckets only count what the profile may see.
	groups = kids.FilterLibraryGroupsByRatings(groups, query.MaxMovieRating, query.MaxTVRating)
	if filter := strings.TrimSpace(query.Filter); filter != "" && filter != "all" && filter != string(models.LocalMediaMatchStatusMatched) && filter != string(models.LocalMediaMatchStatusManual) {
		groups = []models.LocalMediaItemGroup{}
	}
	if q := strings.ToLower(strings.TrimSpace(query.Query)); q != "" {
		filtered := groups[:0]
		for _, g := range groups {
			if strings.Contains(strings.ToLower(g.Title), q) {
				filtered = append(filtered, g)
			}
		}
		groups = filtered
	}
	if mediaType := strings.ToLower(strings.TrimSpace(query.MediaType)); mediaType != "" && mediaType != "all" {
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
		groups = filtered
	}
	alphabetBuckets := remoteMediaAlphabetBuckets(groups)
	if alphabet := strings.ToUpper(strings.TrimSpace(query.Alphabet)); alphabet != "" {
		filtered := groups[:0]
		for _, group := range groups {
			if remoteMediaAlphabetBucket(group.Title) == alphabet {
				filtered = append(filtered, group)
			}
		}
		groups = filtered
	}
	sortRemoteMediaGroups(groups, query.Sort, query.Dir)
	total := len(groups)
	limit := query.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := query.Offset
	if offset < 0 {
		offset = 0
	}
	end := offset + limit
	if end > total {
		end = total
	}
	if offset > total {
		offset = total
	}
	return &models.LocalMediaGroupListResult{Groups: groups[offset:end], Total: total, Limit: limit, Offset: offset, AlphabetBuckets: alphabetBuckets}, nil
}

func remoteMediaAlphabetBuckets(groups []models.LocalMediaItemGroup) []string {
	set := make(map[string]struct{})
	for _, group := range groups {
		set[remoteMediaAlphabetBucket(group.Title)] = struct{}{}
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

func remoteMediaAlphabetBucket(name string) string {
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

func groupItems(library *models.RemoteMediaLibrary, items []models.RemoteMediaItem, cards bool) []models.LocalMediaItemGroup {
	byKey := map[string]*models.LocalMediaItemGroup{}
	order := []string{}
	for _, item := range items {
		g := byKey[item.GroupKey]
		if g == nil {
			g = &models.LocalMediaItemGroup{ID: item.GroupKey, GroupType: "title", LibraryType: item.LibraryType, Title: item.Title, Overview: item.Overview, Certification: item.Certification, Year: item.Year, MatchStatus: models.LocalMediaMatchStatusMatched, Poster: &models.Image{URL: "/api/library/items/" + item.ID + "/artwork/poster", Type: "poster"}, Backdrop: &models.Image{URL: "/api/library/items/" + item.ID + "/artwork/backdrop", Type: "backdrop"}}
			if item.LibraryType == models.LocalMediaLibraryTypeShow {
				g.GroupType = "show"
			}
			applyExternalIDs(g, item.ExternalIDs)
			byKey[item.GroupKey] = g
			order = append(order, item.GroupKey)
		}
		g.ItemCount++
		g.TotalSizeBytes += item.SizeBytes
		g.LatestCreatedAt = latestRemoteTime(g.LatestCreatedAt, item.CreatedAt)
		g.LatestUpdatedAt = latestRemoteTime(g.LatestUpdatedAt, item.UpdatedAt)
		if cards {
			continue
		}
		converted := toLocalItem(library, item)
		if item.LibraryType == models.LocalMediaLibraryTypeMovie {
			g.Items = append(g.Items, converted)
			continue
		}
		seasonIndex := -1
		for i := range g.Seasons {
			if g.Seasons[i].SeasonNumber == item.SeasonNumber {
				seasonIndex = i
				break
			}
		}
		if seasonIndex < 0 {
			g.Seasons = append(g.Seasons, models.LocalMediaSeasonGroup{ID: fmt.Sprintf("%s:s%d", item.GroupKey, item.SeasonNumber), SeasonNumber: item.SeasonNumber, MatchStatus: models.LocalMediaMatchStatusMatched})
			seasonIndex = len(g.Seasons) - 1
		}
		season := &g.Seasons[seasonIndex]
		season.ItemCount++
		episodeIndex := -1
		for i := range season.Episodes {
			if season.Episodes[i].EpisodeNumber == item.EpisodeNumber {
				episodeIndex = i
				break
			}
		}
		if episodeIndex < 0 {
			season.Episodes = append(season.Episodes, models.LocalMediaEpisodeGroup{ID: fmt.Sprintf("%s:s%de%d", item.GroupKey, item.SeasonNumber, item.EpisodeNumber), EpisodeNumber: item.EpisodeNumber, EpisodeTitle: item.EpisodeTitle, MatchStatus: models.LocalMediaMatchStatusMatched})
			episodeIndex = len(season.Episodes) - 1
		}
		ep := &season.Episodes[episodeIndex]
		ep.Items = append(ep.Items, converted)
		ep.ItemCount++
	}
	result := make([]models.LocalMediaItemGroup, 0, len(order))
	for _, key := range order {
		result = append(result, *byKey[key])
	}
	return result
}

func sortRemoteMediaGroups(groups []models.LocalMediaItemGroup, sortBy, dir string) {
	sortMode := strings.TrimSpace(sortBy)
	// An omitted sort preserves the library's historical default (title A-Z),
	// even though clients send their current direction alongside it.
	desc := sortMode != "" && dir == "desc"
	sort.SliceStable(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		cmp := 0
		switch sortMode {
		case "created":
			cmp = compareRemoteTime(a.LatestCreatedAt, b.LatestCreatedAt)
		case "year":
			if a.Year < b.Year {
				cmp = -1
			} else if a.Year > b.Year {
				cmp = 1
			}
		default:
			cmp = strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
		}
		if cmp == 0 {
			cmp = strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
		}
		if cmp == 0 {
			cmp = strings.Compare(a.ID, b.ID)
		}
		if desc {
			return cmp > 0
		}
		return cmp < 0
	})
}

func latestRemoteTime(current *time.Time, candidate time.Time) *time.Time {
	if candidate.IsZero() || (current != nil && !candidate.After(*current)) {
		return current
	}
	value := candidate
	return &value
}

func compareRemoteTime(a, b *time.Time) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}
	if a.Before(*b) {
		return -1
	}
	if a.After(*b) {
		return 1
	}
	return 0
}

func applyExternalIDs(g *models.LocalMediaItemGroup, ids *models.LocalMediaExternalIDs) {
	if ids == nil {
		return
	}
	g.IMDBID = ids.IMDB
	g.TMDBID, _ = strconv.ParseInt(ids.TMDB, 10, 64)
	g.TVDBID, _ = strconv.ParseInt(ids.TVDB, 10, 64)
}

func toLocalItem(library *models.RemoteMediaLibrary, item models.RemoteMediaItem) models.LocalMediaItem {
	return models.LocalMediaItem{ID: item.ID, LibraryID: item.LibraryID, FileName: item.FileName, LibraryType: item.LibraryType, DetectedTitle: item.Title, DetectedYear: item.Year, SeasonNumber: item.SeasonNumber, EpisodeNumber: item.EpisodeNumber, MatchStatus: models.LocalMediaMatchStatusMatched, MatchedName: item.Title, MatchedYear: item.Year, ExternalIDs: item.ExternalIDs, EpisodeTitle: item.EpisodeTitle, SizeBytes: item.SizeBytes, Probe: &models.LocalMediaProbe{DurationSeconds: item.DurationSeconds, SizeBytes: item.SizeBytes, VideoCodec: item.VideoCodec, Width: item.Width, Height: item.Height, HDRFormat: item.HDRFormat, AudioCodecs: []string{item.AudioCodec}}, SourceType: library.Provider, SourceName: strings.Title(library.Provider), SourceServerName: library.ServerName, VersionLabel: item.VersionLabel}
}

func (s *Service) FindMatches(ctx context.Context, query models.LocalMediaMatchQuery) ([]models.LocalMediaMatchedGroup, error) {
	libraries, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	targetType := remoteLookupLibraryType(query.MediaType)
	result := []models.LocalMediaMatchedGroup{}
	for i := range libraries {
		library := libraries[i]
		if targetType != "" && library.Type != targetType {
			continue
		}
		// Scan the full library. ListGroups is paginated (max 200) and title-
		// prefiltered, which drops later titles (e.g. Zootropolis) and alternate
		// localized names that still share IMDB/TMDB/TVDB IDs with the details page.
		items, err := s.repo.ListItems(ctx, library.ID, false)
		if err != nil {
			continue
		}
		for _, g := range groupItems(&library, items, false) {
			if matches(g, query) {
				result = append(result, models.LocalMediaMatchedGroup{
					LibraryID:   library.ID,
					LibraryName: library.Name,
					LibraryType: library.Type,
					Group:       g,
				})
			}
		}
	}
	return result, nil
}

func remoteLookupLibraryType(mediaType string) models.LocalMediaLibraryType {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie":
		return models.LocalMediaLibraryTypeMovie
	case "series", "show", "tv":
		return models.LocalMediaLibraryTypeShow
	default:
		return ""
	}
}

func matches(g models.LocalMediaItemGroup, q models.LocalMediaMatchQuery) bool {
	queryIMDB := strings.TrimSpace(q.IMDBID)
	queryTMDB := strings.TrimSpace(q.TMDBID)
	queryTVDB := strings.TrimSpace(q.TVDBID)
	if queryIMDB != "" && strings.EqualFold(strings.TrimSpace(g.IMDBID), queryIMDB) {
		return true
	}
	if queryTMDB != "" && strconv.FormatInt(g.TMDBID, 10) == queryTMDB {
		return true
	}
	if queryTVDB != "" && strconv.FormatInt(g.TVDBID, 10) == queryTVDB {
		return true
	}
	return q.Title != "" &&
		strings.EqualFold(strings.TrimSpace(g.Title), strings.TrimSpace(q.Title)) &&
		(q.Year == 0 || g.Year == 0 || q.Year == g.Year)
}
