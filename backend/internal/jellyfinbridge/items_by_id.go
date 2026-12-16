package jellyfinbridge

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// itemByID builds any item from its GUID. detailed fetches full metadata.
func (s *Server) itemByID(ctx context.Context, p *principal, u *userState, id string, detailed bool) (dto.BaseItemDto, bool) {
	ref, ok := s.ids.get(id)
	if !ok {
		if profile, ok := s.profileByUserID(id); ok && profile.ID == p.Profile.ID {
			return s.userRootFolder(p), true
		}
		return dto.BaseItemDto{}, false
	}
	// IDs are deterministic, so a kids profile could address any title
	// directly; apply the same restrictions as the listings.
	if !s.kidsAllowsRef(ctx, p.Profile, ref) {
		return dto.BaseItemDto{}, false
	}
	switch ref.Kind {
	case refView:
		if ref.Ctx.ProfileID != p.Profile.ID {
			return dto.BaseItemDto{}, false
		}
		defs := s.viewDefs(p.Profile)
		if strings.HasPrefix(ref.Ctx.ViewKey, localViewPrefix) {
			defs = localViewDefs(s.localLibraries(ctx, p))
		}
		for _, def := range defs {
			if def.Key == ref.Ctx.ViewKey {
				return s.viewItem(p.Profile, def), true
			}
		}
	case refList:
		if ref.Ctx.ProfileID != p.Profile.ID {
			return dto.BaseItemDto{}, false
		}
		for _, list := range s.listFolders(p.Profile) {
			if list.ID == normalizeID(id) {
				return list, true
			}
		}
	case refMovie, refSeries:
		t := titleFromRef(ref)
		if detailed {
			t = s.enrich(ctx, t)
		}
		item := s.titleItem(u, t)
		if detailed {
			item.People = s.people(ctx, t)
			item.RemoteTrailers = s.remoteTrailers(ctx, t)
		}
		return item, true
	case refSeason:
		series := s.seriesRefFrom(s.seriesWithArtwork(seriesInfoFromSeasonRef(ref)))
		series.Ordering = seasonOrdering(ref.Ctx.SeasonOrdering)
		if detailed {
			if details, err := s.seriesDetails(ctx, series.Info, series.Ordering); err == nil && details != nil {
				series = s.refreshSeries(series, details.Title)
				for _, season := range details.Seasons {
					if season.Number == ref.Ctx.Season {
						return s.seasonItem(u, series, season), true
					}
				}
			}
		}
		return s.seasonItem(u, series, models.SeriesSeason{Number: ref.Ctx.Season}), true
	case refEpisode:
		series := s.seriesRefFrom(s.seriesWithArtwork(seriesInfoFromSeasonRef(ref)))
		series.Ordering = seasonOrdering(ref.Ctx.SeasonOrdering)
		if detailed {
			if details, err := s.seriesDetails(ctx, series.Info, series.Ordering); err == nil && details != nil {
				series = s.refreshSeries(series, details.Title)
				for _, season := range details.Seasons {
					if season.Number != ref.Ctx.Season {
						continue
					}
					for _, ep := range season.Episodes {
						if ep.EpisodeNumber == ref.Ctx.Episode {
							s.seasonItem(nil, series, season)
							return s.episodeItem(u, series, episodeFromMetadata(ep)), true
						}
					}
				}
			}
		}
		return s.episodeItem(u, series, episodeInfo{Season: ref.Ctx.Season, Episode: ref.Ctx.Episode, Name: ref.Ctx.Name, Still: ref.Ctx.Thumb}), true
	case refLocal, refLocalSeries, refLocalSeason:
		return s.localItemByRef(ctx, p, u, ref)
	case refChannel:
		return s.channelByRef(ctx, p, ref)
	case refProgram:
		return s.programByRef(ctx, p, ref)
	case refRecording:
		return s.recordingByRef(ctx, p, ref)
	case refPerson:
		item := s.personItem(ctx, id, ref, detailed)
		u.withFavoriteData(&item)
		return item, true
	case refGenre:
		item := s.genreItem(id, ref)
		if detailed {
			s.libraryCounts(ctx, p, func(t dto.BaseItemDto) bool { return containsFold(t.Genres, ref.Ctx.Name) }).apply(&item)
		}
		u.withFavoriteData(&item)
		return item, true
	case refStudio:
		item := s.studioItem(id, ref)
		if detailed {
			s.libraryCounts(ctx, p, func(t dto.BaseItemDto) bool { return containsFold(studioNames(t.Studios), ref.Ctx.Name) }).apply(&item)
		}
		u.withFavoriteData(&item)
		return item, true
	case refYear:
		return s.yearItem(id, ref.Ctx.Year), true
	}
	return dto.BaseItemDto{}, false
}

func imageTagsFor(poster string) map[string]string {
	if poster == "" {
		return nil
	}
	return map[string]string{dto.ImagePrimary: imageTag(poster)}
}

// people returns the top-billed cast, then the directors, writers and
// producers, as Jellyfin people.
func (s *Server) people(ctx context.Context, t titleInfo) []dto.Person {
	if s.deps.Metadata == nil {
		return nil
	}
	var full *models.Title
	if t.MediaType == "series" {
		full, _ = s.deps.Metadata.SeriesInfo(ctx, t.seriesQuery())
	} else {
		full, _ = s.deps.Metadata.MovieDetails(ctx, t.movieQuery())
	}
	if full == nil || full.Credits == nil {
		return nil
	}
	var out []dto.Person
	add := func(tmdbID int64, name, profile, role, kind string) {
		// Without a TMDB ID every such person would share one GUID.
		if tmdbID <= 0 || strings.TrimSpace(name) == "" {
			return
		}
		id := s.ids.putTrusted(refPerson, "tmdb:person:"+strconv.FormatInt(tmdbID, 10), refContext{Name: name, Poster: profile})
		ref, _ := s.ids.get(id)
		out = append(out, dto.Person{Name: name, ID: id, Role: role, Type: kind, PrimaryImageTag: imageTag(imageURLFor(ref, "primary"))})
	}
	for _, member := range full.Credits.Cast {
		if len(out) >= 20 {
			break
		}
		add(member.ID, member.Name, member.ProfileURL, member.Character, "Actor")
	}
	for _, member := range full.Credits.Crew {
		kind := crewPersonKind(member.Job)
		if kind == "" {
			continue
		}
		role := member.Job
		if role == kind {
			role = ""
		}
		add(member.ID, member.Name, member.ProfileURL, role, kind)
	}
	return out
}

// crewPersonKind maps a TMDB crew job to Jellyfin's person kind ("" for jobs
// Jellyfin clients do not show).
func crewPersonKind(job string) string {
	switch job {
	case "Director":
		return "Director"
	case "Screenplay", "Writer", "Story", "Teleplay", "Novel":
		return "Writer"
	case "Producer", "Executive Producer":
		return "Producer"
	}
	return ""
}

// userRootFolder answers /Items/Root and lookups of the user's own GUID.
func (s *Server) userRootFolder(p *principal) dto.BaseItemDto {
	id := s.userID(p.Profile)
	return dto.BaseItemDto{
		Name: "Media Folders", ServerID: s.serverID, ID: id, Type: "UserRootFolder",
		IsFolder: boolPtr(true), LocationType: dto.LocationFileSystem, DisplayPreferencesID: id,
	}
}

func (s *Server) handleRootFolder(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.userRootFolder(principalFrom(r)))
}

// --- shows ---------------------------------------------------------------

func (s *Server) handleSeasons(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	ref, ok := s.ids.get(pathVar(r, "id"))
	if ok && !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
		ok = false
	}
	var items []dto.BaseItemDto
	switch {
	case ok && ref.Kind == refLocalSeries:
		if g, found := s.findLocalGroup(r.Context(), p, ref.Ctx.Extra, ref.Ctx.ViewKey); found {
			items = s.localSeasonItems(s.newUserState(p.Profile.ID), ref.Ctx.Extra, g, p.onePerEpisode)
		}
	case ok && ref.Kind == refSeries:
		items = s.seriesSeasons(r.Context(), s.newUserState(p.Profile.ID), s.seriesRefFrom(titleFromRef(ref)))
	default:
		writeError(w, http.StatusNotFound, "Series not found")
		return
	}
	if special, ok := queryBool(r, "IsSpecialSeason"); ok {
		kept := items[:0]
		for _, item := range items {
			if (item.IndexNumber != nil && *item.IndexNumber == 0) == special {
				kept = append(kept, item)
			}
		}
		items = kept
	}
	if adjacent := normalizeID(queryValue(r, "AdjacentTo")); adjacent != "" {
		items = adjacentItems(items, adjacent)
	}
	writeJSON(w, http.StatusOK, dto.NewQueryResult(items, len(items), 0))
}

// adjacentItems keeps the item with the given ID and its neighbours
// (Jellyfin's AdjacentTo: previous, current, next); none when it is absent.
func adjacentItems(items []dto.BaseItemDto, id string) []dto.BaseItemDto {
	for i, item := range items {
		if item.ID == id {
			return items[max(0, i-1):min(len(items), i+2)]
		}
	}
	return nil
}

func (s *Server) handleEpisodes(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	ref, ok := s.ids.get(pathVar(r, "id"))
	if ok && !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
		ok = false
	}
	if !ok || (ref.Kind != refSeries && ref.Kind != refLocalSeries) {
		writeError(w, http.StatusNotFound, "Series not found")
		return
	}
	season := -1
	if seasonID := queryValue(r, "SeasonId"); seasonID != "" {
		sref, ok := s.ids.get(seasonID)
		if !ok || (sref.Kind != refSeason && sref.Kind != refLocalSeason) {
			writeError(w, http.StatusNotFound, "No season exists with Id "+seasonID)
			return
		}
		season = sref.Ctx.Season
	} else if n := queryValue(r, "Season"); n != "" {
		season = parseIntDefault(n, -1)
	}
	u := s.newUserState(p.Profile.ID)
	var items []dto.BaseItemDto
	if ref.Kind == refLocalSeries {
		if g, found := s.findLocalGroup(r.Context(), p, ref.Ctx.Extra, ref.Ctx.ViewKey); found {
			items = s.localEpisodeItems(u, ref.Ctx.Extra, g, season, p.onePerEpisode)
		}
	} else {
		series := s.seriesRefFrom(titleFromRef(ref))
		if season < 0 {
			items = s.seriesEpisodesWithSpecials(r.Context(), u, series)
		} else {
			items = s.seriesEpisodes(r.Context(), u, series, season)
		}
	}
	// Android TV queues a picked version with its version item as StartItemId;
	// the queue then starts with that version item.
	version, versionOf := "", ""
	if start := normalizeID(queryValue(r, "StartItemId")); start != "" {
		if itemID, ok := s.versionItem(start); ok {
			version, versionOf, start = start, itemID, itemID
		}
		for i, item := range items {
			if item.ID == start {
				items = items[i:]
				break
			}
		}
	}
	if isMissing, ok := queryBool(r, "IsMissing"); ok && isMissing {
		items = nil
	}
	// As in Jellyfin: AdjacentTo applies last, then Random is the only sort
	// (episodes otherwise keep airing order).
	if adjacent := normalizeID(queryValue(r, "AdjacentTo")); adjacent != "" {
		items = adjacentItems(items, adjacent)
	}
	q := itemQuery{StartIndex: parseIntDefault(queryValue(r, "StartIndex"), 0), Limit: parseIntDefault(queryValue(r, "Limit"), 0)}
	if containsFold(queryList(r, "SortBy"), "Random") {
		q.SortBy = []string{"Random"}
	}
	result := s.page(items, q)
	s.withStreamDetails(p, result.Items)
	withPlayableSources(result.Items)
	if version != "" {
		for i := range result.Items {
			if result.Items[i].ID == versionOf {
				asVersion(&result.Items[i], version)
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// handleNextUp lists the next episode of every series in progress.
func (s *Server) handleNextUp(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	u := s.newUserState(p.Profile.ID)
	seriesFilter := normalizeID(queryValue(r, "SeriesId"))
	// Home screens ask without resumable episodes (they are in Continue
	// Watching) and only for series active since a cutoff ("max days in
	// next up"). EnableRewatching (next episodes of finished series) has no
	// source: mediastorm only tracks series in progress.
	enableResumable, set := queryBool(r, "EnableResumable")
	enableResumable = enableResumable || !set
	disableFirst, _ := queryBool(r, "DisableFirstEpisode")
	cutoff := parseDate(queryValue(r, "NextUpDateCutoff"))
	var items []dto.BaseItemDto
	if s.deps.History != nil {
		rows, _ := s.deps.History.ListContinueWatching(p.Profile.ID)
		for _, cw := range rows {
			if cw.NextEpisode == nil || cw.NextEpisode.SeasonNumber <= 0 {
				continue
			}
			if cutoff != nil && cw.UpdatedAt.Before(*cutoff) {
				continue
			}
			if disableFirst && cw.NextEpisode.SeasonNumber == 1 && cw.NextEpisode.EpisodeNumber == 1 {
				continue
			}
			series := s.seriesRefFrom(titleFromWatchState(cw))
			if seriesFilter != "" && series.GUID != seriesFilter {
				continue
			}
			item := s.episodeItem(u, series, episodeFromReference(*cw.NextEpisode))
			if !enableResumable && item.UserData != nil && item.UserData.PlaybackPositionTicks > 0 {
				continue
			}
			items = append(items, item)
		}
	}
	q := itemQuery{StartIndex: parseIntDefault(queryValue(r, "StartIndex"), 0), Limit: parseIntDefault(queryValue(r, "Limit"), 0)}
	result := s.page(items, q)
	s.withStreamDetails(p, result.Items)
	withPlayableSources(result.Items)
	writeJSON(w, http.StatusOK, result)
}

// handleResume lists partially watched movies and episodes.
func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	// Only video resumes exist; the web home also asks for Audio and Book rows.
	if types := queryList(r, "MediaTypes"); len(types) > 0 && !containsFold(types, "Video") {
		writeJSON(w, http.StatusOK, dto.NewQueryResult[dto.BaseItemDto](nil, 0, 0))
		return
	}
	items := s.resumeItems(r.Context(), p, queryValue(r, "ParentId"))
	q := itemQuery{
		StartIndex:   parseIntDefault(queryValue(r, "StartIndex"), 0),
		Limit:        parseIntDefault(queryValue(r, "Limit"), 0),
		IncludeTypes: queryList(r, "IncludeItemTypes"),
		ExcludeTypes: queryList(r, "ExcludeItemTypes"),
	}
	items = s.filterItems(s.newUserState(p.Profile.ID), q, items)
	result := s.page(items, q)
	s.withStreamDetails(p, result.Items)
	withPlayableSources(result.Items)
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) resumeItems(_ context.Context, p *principal, parentID string) []dto.BaseItemDto {
	if s.deps.History == nil {
		return nil
	}
	wantMovies, wantEpisodes := true, true
	if ref, ok := s.ids.get(parentID); ok && ref.Kind == refView {
		wantMovies = ref.Ctx.ViewKey == viewMovies || ref.Ctx.ViewKey == viewTrendingMovies
		wantEpisodes = ref.Ctx.ViewKey == viewShows || ref.Ctx.ViewKey == viewTrendingShows
	}
	rows, err := s.deps.History.ListPlaybackProgress(p.Profile.ID)
	if err != nil {
		return nil
	}
	seriesArt := map[string]titleInfo{}
	if wantEpisodes {
		if cws, err := s.deps.History.ListContinueWatching(p.Profile.ID); err == nil {
			for _, cw := range cws {
				t := titleFromWatchState(cw)
				seriesArt[t.source()] = t
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].UpdatedAt.After(rows[j].UpdatedAt) })
	u := s.newUserState(p.Profile.ID)
	var out []dto.BaseItemDto
	for _, row := range rows {
		if row.HiddenFromContinueWatching || row.Position <= 0 || row.PercentWatched >= 90 {
			continue
		}
		if belowResumeFloor(row.Position, row.PercentWatched) {
			continue
		}
		switch progressMediaType(row.MediaType) {
		case "movie":
			if !wantMovies {
				continue
			}
			t := titleInfo{MediaType: "movie", ID: row.ItemID, Name: row.MovieName, Year: row.Year, ExternalIDs: row.ExternalIDs, AddedAt: row.UpdatedAt}
			if ref, ok := s.ids.get(deriveID(refMovie, t.source())); ok {
				stored := titleFromRef(ref)
				t.Poster, t.Backdrop, t.Logo = stored.Poster, stored.Backdrop, stored.Logo
				t.Name = firstNonEmpty(t.Name, stored.Name)
			}
			if t.Name == "" {
				continue
			}
			out = append(out, s.titleItem(u, t))
		case "episode":
			if !wantEpisodes || row.SeasonNumber <= 0 {
				continue
			}
			st := titleInfo{MediaType: "series", ID: row.SeriesID, Name: row.SeriesName, ExternalIDs: seriesOnlyIDs(row.ExternalIDs)}
			if art, ok := seriesArt[st.source()]; ok {
				st = art
			}
			st = s.seriesWithArtwork(st)
			item := s.episodeItem(u, s.seriesRefFrom(st), episodeInfo{Season: row.SeasonNumber, Episode: row.EpisodeNumber, Name: row.EpisodeName})
			out = append(out, item)
		}
	}
	return out
}

// seriesOnlyIDs drops episode-level external IDs from a progress row.
func seriesOnlyIDs(ext map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range ext {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "episode") {
			continue
		}
		out[k] = v
	}
	return out
}
