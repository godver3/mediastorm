package jellyfinbridge

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/internal/mediaidentity"
	"novastream/models"
)

func (s *Server) episodeItem(u *userState, series seriesRef, ep episodeInfo) dto.BaseItemDto {
	series = s.seriesArtwork(series)
	src := episodeSource(series, ep.Season, ep.Episode)
	ctx := series.Info.context()
	ctx.SeriesName = series.Info.Name
	ctx.SeriesPoster = series.Info.Poster
	ctx.Season = ep.Season
	ctx.SeasonOrdering = seasonOrdering(series.Ordering)
	ctx.Episode = ep.Episode
	ctx.Name = ep.Name
	ctx.Thumb = ep.Still
	ctx.Poster = firstNonEmpty(ep.Still, series.Info.Poster)
	id := s.ids.put(refEpisode, src, ctx)
	if ep.FromMetadata {
		s.ids.refreshEpisode(id, ep.Name, ep.Still)
	}
	seasonID := s.ids.put(refSeason, seasonRefSource(series, ep.Season), refContext{
		Name: seasonName(ep.Season, ""), TitleID: series.Info.ID, ExternalIDs: series.Info.ExternalIDs,
		SeriesName: series.Info.Name, Season: ep.Season, Poster: series.Info.Poster, SeriesPoster: series.Info.Poster, Backdrop: series.Info.Backdrop, SeasonOrdering: seasonOrdering(series.Ordering),
	})
	// Progress and history rows carry neither the still nor a current title
	// ("TBA" when written before the episode aired); what an earlier
	// listing stored for the episode fills in.
	name := ep.Name
	if stored, ok := s.ids.get(id); ok {
		if (name == "" || placeholderName(name)) && stored.Ctx.Name != "" && !placeholderName(stored.Ctx.Name) {
			name = stored.Ctx.Name
		}
	}
	if name == "" {
		name = fmt.Sprintf("Episode %d", ep.Episode)
	}
	item := dto.BaseItemDto{
		Name:                  name,
		ServerID:              s.serverID,
		ID:                    id,
		Type:                  dto.KindEpisode,
		IsFolder:              boolPtr(false),
		MediaType:             dto.MediaTypeVideo,
		VideoType:             "VideoFile",
		Overview:              ep.Overview,
		IndexNumber:           intPtr(ep.Episode),
		ParentIndexNumber:     intPtr(ep.Season),
		ParentID:              seasonID,
		SeasonID:              seasonID,
		SeasonName:            seasonName(ep.Season, ""),
		SeriesID:              series.GUID,
		SeriesName:            series.Info.Name,
		SeriesPrimaryImageTag: imageTag(series.Info.Poster),
		LocationType:          dto.LocationFileSystem,
		PlayAccess:            "Full",
		CanDelete:             boolPtr(false),
		CanDownload:           boolPtr(false),
		SortName:              fmt.Sprintf("%04d%04d", ep.Season, ep.Episode),
		ProviderIDs:           providerIDs(series.Info.ExternalIDs),
	}
	if d := parseDate(ep.AirDate); d != nil {
		item.PremiereDate = d
		item.DateCreated = d
		if y := d.Year(); y > 0 {
			item.ProductionYear = intPtr(y)
		}
	}
	var runtime int64
	if ep.RuntimeMinutes > 0 {
		runtime = int64(ep.RuntimeMinutes) * 60 * ticksPerSecond
		item.RunTimeTicks = int64Ptr(runtime)
	}
	if ref, ok := s.ids.get(id); ok {
		episodeImageFields(&item, ref)
	}
	if series.Info.Backdrop != "" {
		item.ParentBackdropItemID = series.GUID
		item.ParentBackdropImageTags = []string{imageTag(series.Info.Backdrop)}
		item.ParentThumbItemID = series.GUID
		item.ParentThumbImageTag = imageTag(series.Info.Backdrop)
	}
	if series.Info.Logo != "" {
		item.ParentLogoItemID = series.GUID
		item.ParentLogoImageTag = imageTag(series.Info.Logo)
	}
	if u != nil {
		item.UserData = u.userData("episode:"+src, id, runtime)
	}
	return item
}

// --- metadata lookups ----------------------------------------------------

func (t titleInfo) seriesQuery() models.SeriesDetailsQuery {
	q := models.SeriesDetailsQuery{TitleID: t.ID, Name: t.Name, Year: t.Year, IMDBID: t.ExternalIDs["imdb"]}
	q.TMDBID, _ = strconv.ParseInt(t.ExternalIDs["tmdb"], 10, 64)
	q.TVDBID, _ = strconv.ParseInt(t.ExternalIDs["tvdb"], 10, 64)
	return q
}

func (t titleInfo) movieQuery() models.MovieDetailsQuery {
	q := models.MovieDetailsQuery{TitleID: t.ID, Name: t.Name, Year: t.Year, IMDBID: t.ExternalIDs["imdb"]}
	q.TMDBID, _ = strconv.ParseInt(t.ExternalIDs["tmdb"], 10, 64)
	q.TVDBID, _ = strconv.ParseInt(t.ExternalIDs["tvdb"], 10, 64)
	return q
}

// enrich fetches full metadata for a title, keeping the input on failure.
func (s *Server) enrich(ctx context.Context, t titleInfo) titleInfo {
	if s.deps.Metadata == nil {
		return t
	}
	var full *models.Title
	var err error
	if t.MediaType == "series" {
		full, err = s.deps.Metadata.SeriesInfo(ctx, t.seriesQuery())
	} else {
		full, err = s.deps.Metadata.MovieDetails(ctx, t.movieQuery())
	}
	if err != nil || full == nil {
		return t
	}
	rich := titleFromMetadata(*full)
	rich.MediaType = t.MediaType
	if rich.ID == "" {
		rich.ID = t.ID
	}
	rich.ExternalIDs = mediaidentity.MergeExternalIDs(rich.ExternalIDs, t.ExternalIDs) // metadata wins
	rich.AddedAt = t.AddedAt
	// Metadata lookups can come back sparse (e.g. no TMDB key); never let
	// them erase what the listing source already knew.
	rich.Name = firstNonEmpty(rich.Name, t.Name)
	rich.Overview = firstNonEmpty(rich.Overview, t.Overview)
	rich.Poster = firstNonEmpty(rich.Poster, t.Poster)
	rich.Backdrop = firstNonEmpty(rich.Backdrop, t.Backdrop)
	rich.Logo = firstNonEmpty(rich.Logo, t.Logo)
	rich.ReleaseDate = firstNonEmpty(rich.ReleaseDate, t.ReleaseDate)
	rich.Certification = firstNonEmpty(rich.Certification, t.Certification)
	rich.Status = firstNonEmpty(rich.Status, t.Status)
	rich.Network = firstNonEmpty(rich.Network, t.Network)
	if rich.Year == 0 {
		rich.Year = t.Year
	}
	if rich.RuntimeMinutes == 0 {
		rich.RuntimeMinutes = t.RuntimeMinutes
	}
	if len(rich.Genres) == 0 {
		rich.Genres = t.Genres
	}
	if rich.Rating == 0 {
		rich.Rating = t.Rating
	}
	return rich
}

// seriesDetails requests the given ordering; "" (the bridge's normal case)
// lets the metadata service pick its primary ordering.
func (s *Server) seriesDetails(ctx context.Context, t titleInfo, ordering string) (*models.SeriesDetails, error) {
	if s.deps.Metadata == nil {
		return nil, fmt.Errorf("metadata unavailable")
	}
	query := t.seriesQuery()
	query.SeasonType = seasonOrdering(ordering)
	return s.deps.Metadata.SeriesDetails(ctx, query)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// trustedTitle resolves a title's identity from its canonical source ID via
// the metadata service; fallback (shared ref context) only fills gaps when
// the lookup fails.
func (s *Server) trustedTitle(ctx context.Context, mediaType, source string, fallback titleInfo) titleInfo {
	t := titleInfo{MediaType: mediaType, ID: source, ExternalIDs: externalIDsFromSource(mediaType, source)}
	if len(t.ExternalIDs) == 0 {
		t.ExternalIDs = fallback.ExternalIDs
	}
	if source == "" {
		t.ID = fallback.ID
	}
	rich := s.enrich(ctx, t)
	if rich.Name == "" {
		rich.Name = fallback.Name
	}
	if rich.Year == 0 {
		rich.Year = fallback.Year
	}
	return rich
}

// externalIDsFromSource derives provider IDs from a canonical title ID such
// as "tmdb:movie:603", "tvdb:series:121361" or "imdb:tt0944947".
func externalIDsFromSource(mediaType, source string) map[string]string {
	source = strings.ToLower(strings.TrimSpace(source))
	ids := map[string]string{}
	switch {
	case strings.HasPrefix(source, "tmdb:movie:"), strings.HasPrefix(source, "tmdb:tv:"):
		ids["tmdb"] = source[strings.LastIndex(source, ":")+1:]
	case strings.HasPrefix(source, "tvdb:movie:"), strings.HasPrefix(source, "tvdb:series:"):
		ids["tvdb"] = source[strings.LastIndex(source, ":")+1:]
	case strings.HasPrefix(source, "imdb:"):
		ids["imdb"] = strings.TrimPrefix(source, "imdb:")
	case strings.HasPrefix(source, "tt"):
		ids["imdb"] = source
	}
	return ids
}

// sourceExternalIDs returns the title's provider IDs with the ones encoded
// in its canonical source ID taking precedence over stored context.
func sourceExternalIDs(t titleInfo) map[string]string {
	fromID := externalIDsFromSource(t.MediaType, t.ID)
	return titleLevelIDs(mediaidentity.MergeExternalIDs(fromID, mediaidentity.MergeExternalIDs(externalIDsFromSource(t.MediaType, t.source()), t.ExternalIDs)))
}

// titleLevelIDs drops episode-scoped IDs (episodeTmdb, episodeTvdb,
// absoluteEpisode, ...) from a title's external IDs. History rows carry them
// for their episode; copied into a series they would make every episode of
// it look like that one to mediastorm, which then stores a different
// episode's watched flag in that episode's row.
func titleLevelIDs(ext map[string]string) map[string]string {
	if len(ext) == 0 {
		return ext
	}
	out := make(map[string]string, len(ext))
	for key, value := range ext {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "episode") || strings.HasPrefix(lower, "absoluteepisode") {
			continue
		}
		out[key] = value
	}
	return out
}

// maxExtraBackdrops bounds the further backdrops kept per title (each is a
// URL in the shared ID index).
const maxExtraBackdrops = 4

// extraBackdrops lists a title's backdrops after the first, without
// repeats.
func extraBackdrops(first string, images []models.Image) []string {
	var out []string
	seen := map[string]bool{first: true}
	for _, img := range images {
		if img.URL == "" || seen[img.URL] {
			continue
		}
		seen[img.URL] = true
		if out = append(out, img.URL); len(out) >= maxExtraBackdrops {
			break
		}
	}
	return out
}
