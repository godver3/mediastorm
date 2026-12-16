package jellyfinbridge

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/history"
)

func (t titleInfo) key() string { return t.MediaType + ":" + t.source() }

// historyKeys are the user data keys a history row answers to. mediastorm
// stores an episode under one canonical series identity (TMDB when it knows
// one), while the bridge keys an episode by the series identity of the item
// it built, which can be the TVDB one when the TMDB ID is unknown there. An
// episode row therefore also answers to the TMDB and TVDB forms of its ID.
func historyKeys(mediaType, itemID string, ext map[string]string, season, episode int) []string {
	keys := []string{progressKey(mediaType, itemID, ext)}
	if normalizeMediaType(mediaType) != "episode" || episode <= 0 || season < 0 {
		return keys
	}
	for _, series := range []string{
		prefixedID("tmdb:tv:", ext["tmdb"]),
		prefixedID("tvdb:series:", ext["tvdb"]),
	} {
		if series == "" {
			continue
		}
		if key := "episode:" + strings.ToLower(mediaidentity.EpisodeID(series, season, episode)); key != keys[0] {
			keys = append(keys, key)
		}
	}
	return keys
}

func prefixedID(prefix, id string) string {
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	return prefix + id
}

func progressKey(mediaType, itemID string, ext map[string]string) string {
	switch normalizeMediaType(mediaType) {
	case "episode":
		return "episode:" + strings.ToLower(strings.TrimSpace(itemID))
	case "series":
		return "series:" + mediaidentity.CanonicalSeriesID(itemID, ext)
	default:
		return "movie:" + mediaidentity.CanonicalTitleID("movie", itemID, ext)
	}
}

func (u *userState) userData(key, itemID string, runtimeTicks int64) *dto.UserItemData {
	u.load()
	data := &dto.UserItemData{Key: key, ItemID: itemID, IsFavorite: u.favorites[key] || u.isFavoriteID(itemID)}
	if u.watched[key] {
		data.Played = true
		data.PlayCount = 1
	}
	if p, ok := u.progress[key]; ok && !p.HiddenFromContinueWatching {
		pct := p.PercentWatched
		if p.Position > 0 && pct < 90 && !belowResumeFloor(p.Position, pct) {
			data.PlaybackPositionTicks = secondsToTicks(p.Position)
			data.PlayedPercentage = floatPtr(pct)
		}
		if pct >= 90 {
			data.Played = true
			data.PlayCount = max(data.PlayCount, 1)
		}
		updated := p.UpdatedAt.UTC()
		data.LastPlayedDate = &updated
	}
	// Titles watched without playback through mediastorm (marked, or synced
	// from Trakt) have no progress row; their watch date is the last play.
	// mediastorm keeps no play count, so a watched title counts once.
	if at := u.watchedAt[key]; !at.IsZero() && (data.LastPlayedDate == nil || at.After(*data.LastPlayedDate)) {
		at = at.UTC()
		data.LastPlayedDate = &at
	}
	return data
}

// --- item builders -------------------------------------------------------

func (s *Server) imageFields(item *dto.BaseItemDto, poster, backdrop, logo string) {
	tags := map[string]string{}
	if poster != "" {
		tags[dto.ImagePrimary] = imageTag(poster)
	}
	if logo != "" {
		tags[dto.ImageLogo] = imageTag(logo)
	}
	if backdrop != "" {
		tags[dto.ImageThumb] = imageTag(backdrop)
		item.BackdropImageTags = []string{imageTag(backdrop)}
	} else {
		item.BackdropImageTags = nil
	}
	item.ImageTags = tags
}

func (s *Server) storedImageFields(item *dto.BaseItemDto) {
	if ref, ok := s.ids.get(item.ID); ok {
		s.imageFields(item, ref.Ctx.Poster, ref.Ctx.Backdrop, ref.Ctx.Logo)
	}
}

func episodeImageFields(item *dto.BaseItemDto, ref itemRef) {
	item.ImageTags = imageTagsFor(imageURLFor(ref, "primary"))
	if ref.Ctx.Thumb != "" || ref.Ctx.Backdrop != "" {
		item.PrimaryImageAspectRatio = floatPtr(16.0 / 9.0)
	} else if ref.Ctx.Poster != "" {
		item.PrimaryImageAspectRatio = floatPtr(2.0 / 3.0)
	}
}

// titleItem builds a Movie or Series item and registers its GUID.
func (s *Server) titleItem(u *userState, t titleInfo) dto.BaseItemDto {
	src := t.source()
	put := s.ids.put
	if t.trusted {
		put = s.ids.putTrusted
	}
	id := put(t.refKind(), src, t.context())
	// Sparse list/history records only fill gaps in the shared index. The
	// tags must describe what the image endpoint actually serves from it.
	if ref, ok := s.ids.get(id); ok {
		t.Poster, t.Backdrop, t.Logo = ref.Ctx.Poster, ref.Ctx.Backdrop, ref.Ctx.Logo
		t.Backdrops = ref.Ctx.Backdrops
	}
	item := dto.BaseItemDto{
		Name:           t.Name,
		ServerID:       s.serverID,
		ID:             id,
		Etag:           imageTag(src + t.Poster),
		SortName:       sortName(t.Name),
		Overview:       t.Overview,
		Genres:         t.Genres,
		GenreItems:     s.genreItems(t.Genres),
		Studios:        s.studioItems(t.Network),
		ProviderIDs:    providerIDs(t.ExternalIDs),
		PlayAccess:     "Full",
		LocationType:   dto.LocationFileSystem,
		CanDelete:      boolPtr(false),
		CanDownload:    boolPtr(false),
		OfficialRating: t.Certification,
	}
	if t.Year > 0 {
		item.ProductionYear = intPtr(t.Year)
	}
	if d := parseDate(t.ReleaseDate); d != nil {
		item.PremiereDate = d
	} else if t.Year > 0 {
		item.PremiereDate = timePtr(time.Date(t.Year, 1, 1, 0, 0, 0, 0, time.UTC))
	}
	if !t.AddedAt.IsZero() {
		item.DateCreated = timePtr(t.AddedAt.UTC())
	} else if item.PremiereDate != nil {
		item.DateCreated = item.PremiereDate
	}
	if t.Rating > 0 {
		item.CommunityRating = floatPtr(float64(int(t.Rating*10)) / 10)
	}
	if t.CriticRating > 0 {
		item.CriticRating = floatPtr(math.Round(t.CriticRating))
	}
	s.imageFields(&item, t.Poster, t.Backdrop, t.Logo)
	if t.Backdrop != "" {
		for _, b := range t.Backdrops {
			item.BackdropImageTags = append(item.BackdropImageTags, imageTag(b))
		}
	}
	item.PrimaryImageAspectRatio = floatPtr(2.0 / 3.0)
	var runtime int64
	if t.RuntimeMinutes > 0 {
		runtime = int64(t.RuntimeMinutes) * 60 * ticksPerSecond
	}
	if t.MediaType == "series" {
		item.Type = dto.KindSeries
		item.IsFolder = boolPtr(true)
		item.ChildCount = intPtr(1) // unknown until details load; Android TV hides Play at 0
		if tally, ok := s.seasons.Load(id); ok {
			item.ChildCount = intPtr(tally.(seasonTally).all)
		}
		item.MediaType = dto.MediaTypeUnknown
		if t.Status != "" {
			item.Status = seriesStatus(t.Status)
		}
		item.DisplayPreferencesID = id
	} else {
		item.Type = dto.KindMovie
		item.IsFolder = boolPtr(false)
		item.MediaType = dto.MediaTypeVideo
		item.VideoType = "VideoFile"
		if runtime > 0 {
			item.RunTimeTicks = int64Ptr(runtime)
		}
	}
	if u != nil {
		item.UserData = u.userData(t.key(), id, runtime)
		if t.MediaType == "series" {
			s.seriesPlayState(u, seriesRef{Info: t, GUID: id, Src: src}, item.UserData)
		}
	}
	return item
}

func seriesStatus(status string) string {
	switch strings.ToLower(status) {
	case "ended", "canceled", "cancelled":
		return "Ended"
	default:
		return "Continuing"
	}
}

func providerIDs(ext map[string]string) map[string]string {
	if len(ext) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range ext {
		switch strings.ToLower(k) {
		case "tmdb":
			out["Tmdb"] = v
		case "tvdb":
			out["Tvdb"] = v
		case "imdb":
			out["Imdb"] = v
		}
	}
	return out
}

// seriesRef identifies a series when building its seasons and episodes.
type seriesRef struct {
	Info     titleInfo
	GUID     string
	Src      string
	Ordering string
}

// Inherited tags address the parent's GUID, so use that parent's artwork.
func (s *Server) seriesArtwork(series seriesRef) seriesRef {
	if ref, ok := s.ids.get(series.GUID); ok {
		series.Info.Poster = ref.Ctx.Poster
		series.Info.Backdrop = ref.Ctx.Backdrop
		series.Info.Logo = ref.Ctx.Logo
	}
	return series
}

func (s *Server) seriesRefFrom(t titleInfo) seriesRef {
	t.ExternalIDs = titleLevelIDs(t.ExternalIDs)
	src := t.source()
	return seriesRef{Info: t, Src: src, GUID: s.ids.put(refSeries, src, t.context())}
}

func seasonSource(seriesSrc string, number int) string {
	return seriesSrc + "/s" + strconv.Itoa(number)
}

// seasonOrdering is the explicitly requested alternate ordering, or "" for the
// default request. "official"/"default" collapse to "" so default season IDs
// and the metadata cache key stay the same as an unqualified request.
func seasonOrdering(ordering string) string {
	ordering = strings.ToLower(strings.TrimSpace(ordering))
	if ordering == "official" || ordering == "default" {
		return ""
	}
	return ordering
}

func seasonRefSource(series seriesRef, number int) string {
	source := seasonSource(series.Src, number)
	if ordering := seasonOrdering(series.Ordering); ordering != "" {
		source += "/ordering/" + url.PathEscape(ordering)
	}
	return source
}

func episodeSource(series seriesRef, season, episode int) string {
	if id := history.EpisodeItemID(series.Src, series.Info.ExternalIDs, season, episode); id != "" {
		return strings.ToLower(id)
	}
	return strings.ToLower(mediaidentity.EpisodeID(series.Src, season, episode))
}

func seasonName(number int, name string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	if number == 0 {
		return "Specials"
	}
	return fmt.Sprintf("Season %d", number)
}

func (s *Server) seasonItem(u *userState, series seriesRef, season models.SeriesSeason) dto.BaseItemDto {
	series = s.seriesArtwork(series)
	poster := series.Info.Poster
	if season.Image != nil && season.Image.URL != "" {
		poster = season.Image.URL
	}
	ctx := series.Info.context()
	ctx.Season = season.Number
	ctx.SeriesName = series.Info.Name
	ctx.SeriesPoster = series.Info.Poster
	ctx.SeasonOrdering = seasonOrdering(series.Ordering)
	ctx.Poster = poster
	id := s.ids.put(refSeason, seasonRefSource(series, season.Number), ctx)
	if season.Image != nil && season.Image.URL != "" {
		// Episodes can seed this ref with the series poster before seasons
		// are listed. Real season metadata must replace that fallback.
		s.ids.putTrusted(refSeason, seasonRefSource(series, season.Number), refContext{Poster: poster})
	}
	if ref, ok := s.ids.get(id); ok {
		poster = imageURLFor(ref, "primary")
	}
	item := dto.BaseItemDto{
		Name:                    seasonName(season.Number, season.Name),
		ServerID:                s.serverID,
		ID:                      id,
		Type:                    dto.KindSeason,
		IsFolder:                boolPtr(true),
		MediaType:               dto.MediaTypeUnknown,
		Overview:                season.Overview,
		IndexNumber:             intPtr(season.Number),
		ParentID:                series.GUID,
		SeriesID:                series.GUID,
		SeriesName:              series.Info.Name,
		SeriesPrimaryImageTag:   imageTag(series.Info.Poster),
		LocationType:            dto.LocationFileSystem,
		PlayAccess:              "Full",
		SortName:                fmt.Sprintf("%04d", season.Number),
		ChildCount:              intPtr(max(season.EpisodeCount, len(season.Episodes))),
		DisplayPreferencesID:    id,
		PrimaryImageAspectRatio: floatPtr(2.0 / 3.0),
	}
	if poster != "" {
		item.ImageTags = map[string]string{dto.ImagePrimary: imageTag(poster)}
	}
	if series.Info.Backdrop != "" {
		item.ParentBackdropItemID = series.GUID
		item.ParentBackdropImageTags = []string{imageTag(series.Info.Backdrop)}
	}
	if series.Info.Logo != "" {
		item.ParentLogoItemID = series.GUID
		item.ParentLogoImageTag = imageTag(series.Info.Logo)
	}
	if u != nil {
		item.UserData = &dto.UserItemData{Key: seasonSource(series.Src, season.Number), ItemID: id}
		s.seasonPlayState(u, series, season, item.UserData)
		item.UserData.IsFavorite = u.isFavoriteID(id)
	}
	return item
}

// episodeInfo is the normalized episode shape (from metadata or history).
type episodeInfo struct {
	Season         int
	Episode        int
	Name           string
	Overview       string
	Still          string
	RuntimeMinutes int
	AirDate        string
	// FromMetadata marks data from the metadata service (episode lists,
	// continue watching): its title and still replace what an earlier listing
	// stored, such as a "TBA" title from before the episode aired.
	FromMetadata bool
}

func episodeFromMetadata(ep models.SeriesEpisode) episodeInfo {
	info := episodeInfo{
		Season:         ep.SeasonNumber,
		Episode:        ep.EpisodeNumber,
		Name:           ep.Name,
		Overview:       ep.Overview,
		RuntimeMinutes: ep.Runtime,
		AirDate:        firstNonEmpty(ep.AiredDateTimeUTC, ep.AiredDate),
		FromMetadata:   true,
	}
	if ep.Image != nil {
		info.Still = ep.Image.URL
	}
	return info
}

func episodeFromReference(ref models.EpisodeReference) episodeInfo {
	info := episodeInfo{
		Season:         ref.SeasonNumber,
		Episode:        ref.EpisodeNumber,
		Name:           ref.Title,
		Overview:       ref.Overview,
		RuntimeMinutes: ref.RuntimeMinutes,
		AirDate:        firstNonEmpty(ref.AirDateTimeUTC, ref.AirDate),
		FromMetadata:   true,
	}
	if ref.Image != nil {
		info.Still = ref.Image.URL
	}
	return info
}
