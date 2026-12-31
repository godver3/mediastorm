package jellyfinbridge

import (
	"context"
	"log"
	"net/http"
	"sort"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// handleLatest returns the newest items of a view as a plain array.
func (s *Server) handleLatest(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	u := s.newUserState(p.Profile.ID)
	limit := parseIntDefault(queryValue(r, "Limit"), 16)
	if limit <= 0 || limit > 500 {
		limit = 16
	}
	var titles []titleInfo
	if ref, ok := s.ids.get(queryValue(r, "ParentId")); ok && ref.Kind == refView && ref.Ctx.ProfileID == p.Profile.ID {
		if libraryID, ok := strings.CutPrefix(ref.Ctx.ViewKey, localViewPrefix); ok {
			items := s.localViewChildren(r.Context(), p, u, libraryID)
			sortItems(items, []string{"DateCreated"}, "Descending")
			if len(items) > limit {
				items = items[:limit]
			}
			writeJSON(w, http.StatusOK, items)
			return
		}
		switch ref.Ctx.ViewKey {
		case viewLists, viewLiveTV:
		case viewRecordings:
			items := s.recordingItems(r.Context(), p, nil)
			if len(items) > limit {
				items = items[:limit]
			}
			writeJSON(w, http.StatusOK, items)
			return
		default:
			titles = s.viewTitles(r.Context(), p.Profile, ref.Ctx.ViewKey)
		}
	} else if queryValue(r, "ParentId") == "" {
		titles = append(titles, s.viewTitles(r.Context(), p.Profile, viewMovies)...)
		titles = append(titles, s.viewTitles(r.Context(), p.Profile, viewShows)...)
	}
	types := queryList(r, "IncludeItemTypes")
	out := make([]dto.BaseItemDto, 0, limit)
	for _, t := range titles {
		if len(out) >= limit {
			break
		}
		if len(types) > 0 && !containsFold(types, kindForMediaType(t.MediaType)) {
			continue
		}
		out = append(out, s.titleItem(u, t))
	}
	writeJSON(w, http.StatusOK, out)
}

// --- user data -----------------------------------------------------------

func (s *Server) handleFavorite(add bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principalFrom(r)
		ref, ok := s.ids.get(pathVar(r, "id"))
		if ok && !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
			writeError(w, http.StatusNotFound, "Item not found")
			return
		}
		if ok && ref.Kind == refChannel {
			s.setChannelFavorite(w, r, p, ref, add) // livetv_state.go
			return
		}
		if !ok {
			s.writeUserData(w, r, pathVar(r, "id"))
			return
		}
		// setFavorite picks the store by item kind (favorites.go).
		kept, err := s.setFavorite(r.Context(), p, pathVar(r, "id"), ref, add)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !kept {
			s.writeUserData(w, r, pathVar(r, "id"))
			return
		}
		s.views.invalidate(p.Profile.ID)
		s.invalidateUserState(p.Profile.ID)
		s.writeUserData(w, r, pathVar(r, "id"))
		s.notifyUserData(r.Context(), p, pathVar(r, "id"))
	}
}

func (s *Server) handlePlayed(played bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principalFrom(r)
		ref, ok := s.ids.get(pathVar(r, "id"))
		if ok && !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
			writeError(w, http.StatusNotFound, "Item not found")
			return
		}
		if ok && (s.deps.History != nil || ref.Kind == refRecording) {
			s.markPlayed(r.Context(), p, ref, played)
			s.views.invalidate(p.Profile.ID)
			s.invalidateUserState(p.Profile.ID)
		}
		s.writeUserData(w, r, pathVar(r, "id"))
		if ok {
			s.notifyUserData(r.Context(), p, pathVar(r, "id"))
		}
	}
}

// markAlsoHeld marks the later episodes of a file listed once, numbered 5-6,
// as the first: the watch history keeps every episode on its own. fileID
// names the file that played; "" counts every file of the episode.
func (s *Server) markAlsoHeld(ctx context.Context, p *principal, ref itemRef, fileID string, played bool) {
	for _, n := range s.localEpisodesAlsoHeld(ctx, p, ref, fileID) {
		later := ref
		later.Ctx.Episode, later.Ctx.Name = n, ""
		if mediaType, id, ok := localProgressIdentity(later); ok {
			_, _ = s.deps.History.UpdateWatchHistory(p.Profile.ID, models.WatchHistoryUpdate{
				MediaType: mediaType, ItemID: id, Watched: &played, ExternalIDs: ref.Ctx.ExternalIDs,
				SeasonNumber: ref.Ctx.Season, EpisodeNumber: n, SeriesName: ref.Ctx.SeriesName,
			})
		}
	}
}

func (s *Server) markPlayed(ctx context.Context, p *principal, ref itemRef, played bool) {
	if ref.Kind == refRecording {
		// Recordings keep their own watched state (for "keep until watched").
		if s.deps.RecordingWatched != nil && ref.Ctx.ProfileID == p.Profile.ID {
			if err := s.deps.RecordingWatched(p.Profile.ID, ref.Source, played); err != nil {
				log.Printf("[jellyfin-bridge] marking recording %s played: %v", ref.Source, err)
			}
		}
		return
	}
	if s.deps.History == nil {
		return
	}
	update := func(u models.WatchHistoryUpdate) {
		u.Watched = &played
		_, _ = s.deps.History.UpdateWatchHistory(p.Profile.ID, u)
	}
	switch ref.Kind {
	case refMovie:
		t := titleFromRef(ref)
		update(models.WatchHistoryUpdate{MediaType: "movie", ItemID: t.source(), Name: t.Name, Year: t.Year, ExternalIDs: sourceExternalIDs(t)})
	case refLocal:
		if mediaType, id, ok := localProgressIdentity(ref); ok {
			u := models.WatchHistoryUpdate{MediaType: mediaType, ItemID: id, Name: ref.Ctx.Name, Year: ref.Ctx.Year, ExternalIDs: ref.Ctx.ExternalIDs}
			if mediaType == "episode" {
				u.SeasonNumber, u.EpisodeNumber, u.SeriesName = ref.Ctx.Season, ref.Ctx.Episode, ref.Ctx.SeriesName
			}
			update(u)
			s.markAlsoHeld(ctx, p, ref, "", played)
		}
	case refEpisode:
		series := seriesInfoFromSeasonRef(ref)
		update(models.WatchHistoryUpdate{
			MediaType: "episode", ItemID: ref.Source, Name: ref.Ctx.Name, ExternalIDs: sourceExternalIDs(series),
			SeasonNumber: ref.Ctx.Season, EpisodeNumber: ref.Ctx.Episode, SeriesID: series.source(), SeriesName: series.Name,
		})
	case refLocalSeries, refLocalSeason:
		season := -1
		if ref.Kind == refLocalSeason {
			season = ref.Ctx.Season
		}
		if g, ok := s.findLocalGroup(ctx, p, ref.Ctx.Extra, ref.Ctx.ViewKey); ok {
			for _, item := range s.localEpisodeItems(nil, ref.Ctx.Extra, g, season, p.onePerEpisode) {
				if eref, ok := s.ids.get(item.ID); ok {
					s.markPlayed(ctx, p, eref, played)
				}
			}
		}
	case refSeason, refSeries:
		var series titleInfo
		season := -1
		if ref.Kind == refSeries {
			series = titleFromRef(ref)
		} else {
			series = seriesInfoFromSeasonRef(ref)
			season = ref.Ctx.Season
		}
		sr := s.seriesRefFrom(series)
		for _, item := range s.seriesEpisodes(ctx, nil, sr, season) {
			if eref, ok := s.ids.get(item.ID); ok {
				s.markPlayed(ctx, p, eref, played)
			}
		}
	}
}

func (s *Server) writeUserData(w http.ResponseWriter, r *http.Request, id string) {
	p := principalFrom(r)
	writeJSON(w, http.StatusOK, s.userDataFor(r.Context(), p, s.newUserState(p.Profile.ID), id))
}

// userDataFor is an item's current user data (favorite, played, position).
func (s *Server) userDataFor(ctx context.Context, p *principal, u *userState, id string) dto.UserItemData {
	if item, ok := s.itemByID(ctx, p, u, id, false); ok && item.UserData != nil {
		data := *item.UserData
		data.ItemID = normalizeID(id)
		return data
	}
	return dto.UserItemData{Key: normalizeID(id), ItemID: normalizeID(id)}
}

func (s *Server) handleUserData(w http.ResponseWriter, r *http.Request) {
	s.writeUserData(w, r, pathVar(r, "id"))
}

// --- empty-but-valid stubs ----------------------------------------------

func emptyQueryResult(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, dto.NewQueryResult[dto.BaseItemDto](nil, 0, 0))
}

func emptyArray(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}

func emptyObject(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleThemeMedia(w http.ResponseWriter, r *http.Request) {
	owner := normalizeID(pathVar(r, "id"))
	empty := map[string]any{"OwnerId": owner, "Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}
	writeJSON(w, http.StatusOK, map[string]any{
		"ThemeVideosResult":     empty,
		"ThemeSongsResult":      empty,
		"SoundtrackSongsResult": empty,
	})
}

// handleItemFilters serves /Items/Filters (QueryFiltersLegacy: genre names,
// official ratings, years) and /Items/Filters2 (QueryFilters: genres as
// name/ID pairs that /Items?GenreIds= resolves) from the items of a library,
// or of the profile's movies and shows without one.
func (s *Server) handleItemFilters(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	q := parseItemQuery(r)
	source := itemQuery{ParentID: q.ParentID, IncludeTypes: q.IncludeTypes, ExcludeTypes: q.ExcludeTypes, Recursive: true, itemFilters: itemFilters{MediaTypes: q.MediaTypes}}
	if source.ParentID == "" && len(source.IncludeTypes) == 0 {
		source.IncludeTypes = []string{dto.KindMovie, dto.KindSeries}
	}
	genres := map[string]string{} // lowercased -> as first seen
	ratings := map[string]bool{}
	years := map[int]bool{}
	for _, item := range s.queryItems(r.Context(), p, source) {
		for _, g := range item.Genres {
			if key := strings.ToLower(strings.TrimSpace(g)); key != "" && genres[key] == "" {
				genres[key] = strings.TrimSpace(g)
			}
		}
		if item.OfficialRating != "" {
			ratings[item.OfficialRating] = true
		}
		if item.ProductionYear != nil {
			years[*item.ProductionYear] = true
		}
	}
	genreList := make([]string, 0, len(genres))
	for _, g := range genres {
		genreList = append(genreList, g)
	}
	sort.Slice(genreList, func(i, j int) bool { return strings.ToLower(genreList[i]) < strings.ToLower(genreList[j]) })
	if strings.HasSuffix(strings.ToLower(r.URL.Path), "/filters2") {
		pairs := make([]dto.NameGuidPair, 0, len(genreList))
		for _, g := range genreList {
			pairs = append(pairs, dto.NameGuidPair{Name: g, ID: s.genreID(g)})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"Genres": pairs, "Tags": []string{}, "AudioLanguages": []any{}, "SubtitleLanguages": []any{},
		})
		return
	}
	ratingList := make([]string, 0, len(ratings))
	for rating := range ratings {
		ratingList = append(ratingList, rating)
	}
	sort.Strings(ratingList)
	yearList := make([]int, 0, len(years))
	for y := range years {
		yearList = append(yearList, y)
	}
	sort.Ints(yearList)
	writeJSON(w, http.StatusOK, map[string]any{
		"Genres": genreList, "Tags": []string{}, "OfficialRatings": ratingList, "Years": yearList,
	})
}
