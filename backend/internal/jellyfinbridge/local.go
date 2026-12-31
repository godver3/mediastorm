package jellyfinbridge

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/services/localmedia"
)

// Local (and Plex/Jellyfin-synced) libraries are real files with a fixed
// stream path, so they become ordinary Jellyfin libraries. Everything goes
// through mediastorm's library handlers in-process, which apply per-library
// access policy for the caller's account and profile.

const (
	refLocalSeries  = "localseries"
	refLocalSeason  = "localseason"
	localViewPrefix = "lib:"
)

type localLibrary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // movie | show | other
}

type localGroupCache struct {
	mu      sync.Mutex
	entries map[string]localGroupEntry
}

type localGroupEntry struct {
	at     time.Time
	groups []models.LocalMediaItemGroup
}

var localGroups = &localGroupCache{entries: map[string]localGroupEntry{}}

func (s *Server) localLibraries(ctx context.Context, p *principal) []localLibrary {
	if s.deps.Handlers.LocalLibraries == nil {
		return nil
	}
	q := url.Values{"profileId": {p.Profile.ID}}
	var libs []localLibrary
	if _, err := callJSON(s.deps.Handlers.LocalLibraries, internalRequest(ctx, p, http.MethodGet, "/api/library/libraries?"+q.Encode(), nil, nil), &libs); err != nil {
		return nil
	}
	out := libs[:0]
	for _, lib := range libs {
		if lib.Type == "movie" || lib.Type == "show" {
			out = append(out, lib)
		}
	}
	return out
}

func (s *Server) localLibraryGroups(ctx context.Context, p *principal, libraryID string) []models.LocalMediaItemGroup {
	key := p.Profile.ID + "|" + libraryID
	localGroups.mu.Lock()
	if e, ok := localGroups.entries[key]; ok && time.Since(e.at) < viewCacheTTL {
		localGroups.mu.Unlock()
		return e.groups
	}
	localGroups.mu.Unlock()
	if s.deps.Handlers.LocalGroups == nil {
		return nil
	}
	q := url.Values{"profileId": {p.Profile.ID}, "limit": {"100000"}, "offset": {"0"}}
	var res models.LocalMediaGroupListResult
	req := internalRequest(ctx, p, http.MethodGet, "/api/library/libraries/"+url.PathEscape(libraryID)+"/groups?"+q.Encode(), nil, map[string]string{"libraryID": libraryID})
	if _, err := callJSON(s.deps.Handlers.LocalGroups, req, &res); err != nil {
		return nil
	}
	localGroups.mu.Lock()
	for k, e := range localGroups.entries {
		if time.Since(e.at) > viewCacheTTL {
			delete(localGroups.entries, k)
		}
	}
	localGroups.entries[key] = localGroupEntry{at: time.Now(), groups: res.Groups}
	localGroups.mu.Unlock()
	return res.Groups
}

func (s *Server) findLocalGroup(ctx context.Context, p *principal, libraryID, groupID string) (models.LocalMediaItemGroup, bool) {
	for _, g := range s.localLibraryGroups(ctx, p, libraryID) {
		if g.ID == groupID {
			return g, true
		}
	}
	return models.LocalMediaItemGroup{}, false
}

func groupImage(primary, text *models.Image) string {
	if primary != nil && primary.URL != "" {
		return primary.URL
	}
	if text != nil {
		return text.URL
	}
	return ""
}

func groupExternalIDs(g models.LocalMediaItemGroup) map[string]string {
	ids := map[string]string{}
	if g.TMDBID > 0 {
		ids["tmdb"] = strconv.FormatInt(g.TMDBID, 10)
	}
	if g.TVDBID > 0 {
		ids["tvdb"] = strconv.FormatInt(g.TVDBID, 10)
	}
	if g.IMDBID != "" {
		ids["imdb"] = g.IMDBID
	}
	return ids
}

// localTitle describes a group: the details stored with its match, under the
// group's own name, picture and IDs.
func localTitle(g models.LocalMediaItemGroup, file *models.LocalMediaItem, mediaType string) titleInfo {
	var t titleInfo
	if file != nil && file.Metadata != nil {
		t = titleFromMetadata(*file.Metadata)
	}
	t.MediaType, t.Name, t.Overview, t.Year = mediaType, g.Title, g.Overview, g.Year
	t.ExternalIDs, t.Certification = groupExternalIDs(g), g.Certification
	t.Poster, t.Backdrop = groupImage(g.Poster, g.TextPoster), groupImage(g.Backdrop, g.TextBackdrop)
	t.Backdrops, t.trusted = nil, false
	if g.LatestCreatedAt != nil {
		t.AddedAt = *g.LatestCreatedAt
	}
	return t
}

// localRuntime is a file's exact length, when it was probed.
func localRuntime(file models.LocalMediaItem) *int64 {
	if file.Probe == nil || file.Probe.DurationSeconds <= 0 {
		return nil
	}
	return int64Ptr(secondsToTicks(file.Probe.DurationSeconds))
}

// A file can hold several episodes ("S01E05-E06"). Jellyfin lists it once,
// numbered 5-6; Plex lists it once per episode, every entry playing the file.
// The later entries' sources are the file's ID with "#" and the episode.

// localEpisode is one entry of a local season.
type localEpisode struct {
	group    models.LocalMediaEpisodeGroup
	number   int
	end      int    // listed once: the last episode one of its files holds
	part     int    // listed apart: the later episode this entry is (0: the first)
	file     string // the file a later episode plays: the best one holding it
	name     string
	overview string
	still    *models.Image
}

func (e localEpisode) source() string {
	if e.part > 0 {
		return localSource(e.file, e.part)
	}
	return e.group.Items[0].ID
}

func localSource(fileID string, part int) string {
	if part == 0 {
		return fileID
	}
	return fileID + "#" + strconv.Itoa(part)
}

// localPart splits a local source into its file and later episode.
func localPart(source string) (fileID string, part int) {
	fileID, n, ok := strings.Cut(source, "#")
	if !ok {
		return source, 0
	}
	part, _ = strconv.Atoi(n)
	return fileID, part
}

// localSeasonEpisodes lists a season's entries, in order; apart lists a file
// that holds several episodes once per episode the season has no file of its
// own for, each episode once.
func localSeasonEpisodes(season models.LocalMediaSeasonGroup, apart bool) []localEpisode {
	listed := map[int]bool{}
	for _, ep := range season.Episodes {
		listed[ep.EpisodeNumber] = listed[ep.EpisodeNumber] || len(ep.Items) > 0
	}
	var out []localEpisode
	for _, ep := range season.Episodes {
		if len(ep.Items) == 0 {
			continue
		}
		e := localEpisode{group: ep, number: ep.EpisodeNumber, name: ep.EpisodeTitle, overview: ep.EpisodeOverview, still: ep.EpisodeImage}
		end := ep.EpisodeNumber
		for _, f := range ep.Items { // a file of several episodes may be any version
			end = max(end, f.EpisodeNumberEnd)
		}
		if !apart && end > ep.EpisodeNumber {
			e.end = end
		}
		out = append(out, e)
		for n := ep.EpisodeNumber + 1; apart && n <= end; n++ {
			if listed[n] {
				continue
			}
			listed[n] = true
			later := localEpisode{group: ep, number: n, part: n}
			for _, f := range ep.Items {
				if f.EpisodeNumberEnd < n {
					continue
				}
				later.file = f.ID
				for _, info := range f.LaterEpisodes {
					if info.EpisodeNumber == n {
						later.name, later.overview, later.still = info.EpisodeTitle, info.EpisodeOverview, info.EpisodeImage
					}
				}
				break
			}
			out = append(out, later)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].number < out[j].number })
	return out
}

// localMovieItem builds a Movie from a movie-library group. The first file is
// the item, further ones are its versions (localVersions).
func (s *Server) localMovieItem(u *userState, libraryID string, g models.LocalMediaItemGroup) (dto.BaseItemDto, bool) {
	if len(g.Items) == 0 {
		return dto.BaseItemDto{}, false
	}
	file := g.Items[0]
	t := localTitle(g, &file, "movie")
	t.ID = firstNonEmpty(file.MatchedTitleID, "localmedia:"+file.ID)
	t.Name = firstNonEmpty(g.Title, file.DetectedTitle, file.FileName)
	ctx := t.context()
	ctx.Extra = libraryID
	id := s.ids.putTrusted(refLocal, file.ID, ctx)
	item := s.titleItem(u, t)
	// titleItem registered the catalog identity; point this item at the file.
	item.ID = id
	s.storedImageFields(&item)
	if item.UserData != nil {
		item.UserData.ItemID = id
	}
	if runtime := localRuntime(file); runtime != nil {
		item.RunTimeTicks = runtime
	}
	item.Container = localContainer(file)
	return item, true
}

// localFiles returns the files a local movie or episode has: the item's own
// first. A later episode of a file has the files that hold it.
func (s *Server) localFiles(ctx context.Context, p *principal, ref itemRef) []models.LocalMediaItem {
	fileID, part := localPart(ref.Source)
	for _, g := range s.localLibraryGroups(ctx, p, ref.Ctx.Extra) {
		if ref.Ctx.ViewKey == "" {
			if len(g.Items) > 0 && g.Items[0].ID == fileID {
				return g.Items
			}
			continue
		}
		if g.ID != ref.Ctx.ViewKey {
			continue
		}
		for _, season := range g.Seasons {
			for _, ep := range season.Episodes {
				if part == 0 {
					if len(ep.Items) > 0 && ep.Items[0].ID == fileID {
						return ep.Items
					}
					continue
				}
				var holding []models.LocalMediaItem
				found := false
				for _, f := range ep.Items {
					if f.EpisodeNumberEnd >= part {
						holding = append(holding, f)
						found = found || f.ID == fileID
					}
				}
				if found {
					return holding
				}
			}
		}
	}
	return nil
}

// localVersions offers every file of a title that has several. As in
// Jellyfin, the first one's ID is the item's own.
func (s *Server) localVersions(ctx context.Context, p *principal, item *dto.BaseItemDto, ref itemRef) {
	files := s.localFiles(ctx, p, ref)
	if len(files) < 2 {
		return
	}
	_, part := localPart(ref.Source)
	var versions []dto.MediaSourceInfo
	s.releases.mu.Lock()
	defer s.releases.mu.Unlock()
	for i, f := range files {
		id := item.ID
		if i > 0 {
			id = deriveID(refLocal, localSource(f.ID, part))
			s.releases.addVersionLocked(id, item.ID)
		}
		versions = append(versions, localVersion(id, f))
	}
	item.MediaSources = versions
}

// localVersion describes a library file that is not opened yet.
func localVersion(id string, f models.LocalMediaItem) dto.MediaSourceInfo {
	v := versionStub(id, strings.TrimSuffix(f.FileName, fileExt(f.FileName)), localRuntime(f))
	v.Container = localContainer(f)
	if f.SizeBytes > 0 {
		v.Size = int64Ptr(f.SizeBytes)
	}
	return v
}

// localContainer is the container of a library file. What an NZB's release
// holds shows only once it plays; mostly it is Matroska.
func localContainer(file models.LocalMediaItem) string {
	if localmedia.IsNZBFile(file.FileName) {
		return "mkv"
	}
	return strings.TrimPrefix(strings.ToLower(fileExt(file.FileName)), ".")
}

func fileExt(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i:]
	}
	return ""
}

func (s *Server) localSeriesInfo(g models.LocalMediaItemGroup) titleInfo {
	var file *models.LocalMediaItem
	for i := range g.Seasons {
		for j := range g.Seasons[i].Episodes {
			if items := g.Seasons[i].Episodes[j].Items; file == nil && len(items) > 0 {
				file = &items[0]
			}
		}
	}
	t := localTitle(g, file, "series")
	t.ID = "localseries:" + g.ID
	return t
}

// localSeriesItem builds a Series for a show-library group.
func (s *Server) localSeriesItem(u *userState, libraryID string, g models.LocalMediaItemGroup, apart bool) dto.BaseItemDto {
	t := s.localSeriesInfo(g)
	ctx := t.context()
	ctx.Extra = libraryID
	ctx.ViewKey = g.ID
	id := s.ids.putTrusted(refLocalSeries, libraryID+"/"+g.ID, ctx)
	item := s.titleItem(u, t)
	item.ID = id
	s.storedImageFields(&item)
	item.DisplayPreferencesID = id
	item.ChildCount = intPtr(len(g.Seasons))
	series := s.localSeriesRef(libraryID, g)
	total, unplayed := localEpisodeCounts(u, series, g, -1, apart)
	item.RecursiveItemCount = intPtr(total)
	if len(series.Info.ExternalIDs) > 0 { // unmatched shows keep no watch state
		applyCounts(item.UserData, total, unplayed)
	}
	if item.UserData != nil {
		item.UserData.ItemID = id
	}
	return item
}

func (s *Server) localSeriesRef(libraryID string, g models.LocalMediaItemGroup) seriesRef {
	t := s.localSeriesInfo(g)
	ctx := t.context()
	ctx.Extra = libraryID
	ctx.ViewKey = g.ID
	return seriesRef{Info: t, Src: libraryID + "/" + g.ID, GUID: s.ids.putTrusted(refLocalSeries, libraryID+"/"+g.ID, ctx)}
}

func (s *Server) localSeasonItems(u *userState, libraryID string, g models.LocalMediaItemGroup, apart bool) []dto.BaseItemDto {
	series := s.localSeriesRef(libraryID, g)
	var out []dto.BaseItemDto
	for _, season := range g.Seasons {
		ctx := series.Info.context()
		ctx.Extra = libraryID
		ctx.ViewKey = g.ID
		ctx.Season = season.SeasonNumber
		ctx.SeriesName = series.Info.Name
		ctx.SeriesPoster = series.Info.Poster
		id := s.ids.putTrusted(refLocalSeason, series.Src+"/s"+strconv.Itoa(season.SeasonNumber), ctx)
		item := s.seasonItem(u, series, models.SeriesSeason{Number: season.SeasonNumber, EpisodeCount: len(localSeasonEpisodes(season, apart))})
		item.ID = id
		s.storedImageFields(&item)
		item.DisplayPreferencesID = id
		total, unplayed := localEpisodeCounts(u, series, g, season.SeasonNumber, apart)
		item.RecursiveItemCount = intPtr(total)
		if len(series.Info.ExternalIDs) > 0 {
			applyCounts(item.UserData, total, unplayed)
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) localEpisodeItems(u *userState, libraryID string, g models.LocalMediaItemGroup, seasonNumber int, apart bool) []dto.BaseItemDto {
	series := s.localSeriesRef(libraryID, g)
	// Direct episode requests must register the local season IDs they expose.
	s.localSeasonItems(nil, libraryID, g, apart)
	var out []dto.BaseItemDto
	for _, season := range g.Seasons {
		if seasonNumber >= 0 && season.SeasonNumber != seasonNumber {
			continue
		}
		seasonID := deriveID(refLocalSeason, series.Src+"/s"+strconv.Itoa(season.SeasonNumber))
		for _, ep := range localSeasonEpisodes(season, apart) {
			file := ep.group.Items[0]
			for _, f := range ep.group.Items {
				if ep.part > 0 && f.ID == ep.file {
					file = f
				}
			}
			info := episodeInfo{Season: season.SeasonNumber, Episode: ep.number, Name: ep.name, Overview: ep.overview}
			if ep.still != nil {
				info.Still = ep.still.URL
			}
			if file.Probe != nil && file.Probe.DurationSeconds > 0 {
				info.RuntimeMinutes = int(file.Probe.DurationSeconds / 60)
			}
			item := s.episodeItem(u, series, info)
			ctx := series.Info.context()
			ctx.Extra = libraryID
			ctx.ViewKey = g.ID
			ctx.Season, ctx.Episode, ctx.Name, ctx.Thumb = info.Season, info.Episode, info.Name, info.Still
			ctx.SeriesName = series.Info.Name
			ctx.SeriesPoster = series.Info.Poster
			id := s.ids.putTrusted(refLocal, ep.source(), ctx)
			item.ID = id
			if ref, ok := s.ids.get(id); ok {
				episodeImageFields(&item, ref)
			}
			if ep.end > 0 {
				item.IndexNumberEnd = intPtr(ep.end)
			}
			item.SeasonID = seasonID
			item.ParentID = seasonID
			if runtime := localRuntime(file); runtime != nil {
				item.RunTimeTicks = runtime
			}
			if item.UserData != nil {
				item.UserData.ItemID = id
			}
			out = append(out, item)
		}
	}
	return out
}
