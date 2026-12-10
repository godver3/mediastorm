package jellyfinbridge

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

const (
	kindPerson = "Person"

	// programSearchWindow is how far ahead the guide is searched.
	programSearchWindow = 48 * time.Hour
	// maxProgramHits and maxEpisodeHits bound search results that come from
	// scanning (a common word would match half the guide).
	maxProgramHits = 200
	maxEpisodeHits = 100
)

// searchOthers answers the parts of a search beyond movies, series and
// channels that the query asks for by type: people, episodes, collections,
// playlists and guide programmes. Clients search each of these in their own
// row (jellyfin-web, Android TV), always naming the type.
func (s *Server) searchOthers(ctx context.Context, p *principal, u *userState, q itemQuery) []dto.BaseItemDto {
	if len(q.IncludeTypes) == 0 {
		return nil
	}
	explicit := func(kind string) bool { return typeListHas(q.IncludeTypes, kind) && q.wants(kind) }
	var out []dto.BaseItemDto
	if explicit(kindPerson) {
		out = append(out, s.searchPersons(ctx, p, q.SearchTerm)...)
	}
	if explicit(dto.KindEpisode) {
		out = append(out, s.searchEpisodes(ctx, p, u, q.SearchTerm)...)
	}
	if explicit(dto.KindBoxSet) {
		out = append(out, filterItemsByName(s.listFolders(p.Profile), q.SearchTerm)...)
	}
	if explicit(kindPlaylist) {
		out = append(out, filterItemsByName(s.playlistFolders(p.Profile), q.SearchTerm)...)
	}
	if explicit(dto.KindProgram) {
		out = append(out, s.searchPrograms(ctx, p, q.SearchTerm)...)
	}
	return out
}

func filterItemsByName(items []dto.BaseItemDto, term string) []dto.BaseItemDto {
	term = strings.ToLower(strings.TrimSpace(term))
	out := items[:0:0]
	for _, item := range items {
		if strings.Contains(strings.ToLower(item.Name), term) {
			out = append(out, item)
		}
	}
	return out
}

// searchPersons finds people through TMDB, as mediastorm's own search does.
func (s *Server) searchPersons(ctx context.Context, p *principal, term string) []dto.BaseItemDto {
	if s.deps.Metadata == nil || strings.TrimSpace(term) == "" || isCuratedKidsProfile(p.Profile) {
		return nil
	}
	results, err := s.deps.Metadata.Search(ctx, term, "person")
	if err != nil {
		return nil
	}
	var out []dto.BaseItemDto
	for _, res := range results {
		person := res.Title
		if person.MediaType != "person" || person.TMDBID <= 0 || strings.TrimSpace(person.Name) == "" {
			continue
		}
		poster := ""
		if person.Poster != nil {
			poster = person.Poster.URL
		}
		id := s.ids.putTrusted(refPerson, "tmdb:person:"+strconv.FormatInt(person.TMDBID, 10), refContext{Name: person.Name, Poster: poster})
		if ref, ok := s.ids.get(id); ok {
			out = append(out, s.personItem(ctx, id, ref, false))
		}
	}
	return out
}

// searchEpisodes finds episodes of the profile's shows by title. There is no
// episode catalog to search, so this looks through the episodes the bridge
// has listed before (any season a client opened); only the profile's own
// shows count, so other profiles' browsing stays private.
func (s *Server) searchEpisodes(ctx context.Context, p *principal, u *userState, term string) []dto.BaseItemDto {
	term = strings.ToLower(strings.TrimSpace(term))
	if len([]rune(term)) < 2 {
		return nil
	}
	shows := map[string]bool{}
	for _, t := range s.viewTitles(ctx, p.Profile, viewShows) {
		shows[t.source()] = true
	}
	if len(shows) == 0 {
		return nil
	}
	type hit struct {
		id  string
		ref itemRef
	}
	var hits []hit
	s.ids.each(refEpisode, func(id string, ref itemRef) bool {
		if strings.Contains(strings.ToLower(ref.Ctx.Name), term) && shows[seriesInfoFromSeasonRef(ref).source()] {
			hits = append(hits, hit{id, ref})
		}
		return true
	})
	// All hits are ordered before the cut: map order would change the hits
	// (and the pages) on every request.
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i].ref.Ctx, hits[j].ref.Ctx
		if c := strings.Compare(strings.ToLower(a.SeriesName), strings.ToLower(b.SeriesName)); c != 0 {
			return c < 0
		}
		if a.Season != b.Season {
			return a.Season < b.Season
		}
		if a.Episode != b.Episode {
			return a.Episode < b.Episode
		}
		return hits[i].id < hits[j].id
	})
	if len(hits) > maxEpisodeHits {
		hits = hits[:maxEpisodeHits]
	}
	out := make([]dto.BaseItemDto, 0, len(hits))
	for _, h := range hits {
		if item, ok := s.itemByID(ctx, p, u, h.id, false); ok {
			out = append(out, item)
		}
	}
	return out
}

// searchPrograms searches the guide's titles from now on (jellyfin-web's
// Programs search row and the rows of its Live TV search).
func (s *Server) searchPrograms(ctx context.Context, p *principal, term string) []dto.BaseItemDto {
	term = strings.ToLower(strings.TrimSpace(term))
	if term == "" || s.deps.EPG == nil || p.Profile.IsKidsProfile {
		return nil
	}
	byTvg := s.channelsByTvg(s.liveChannels(ctx, p), nil)
	if len(byTvg) == 0 {
		return nil
	}
	ids := make([]string, 0, len(byTvg))
	for tvg := range byTvg {
		ids = append(ids, tvg)
	}
	now := time.Now()
	offset := s.epgOffset(p)
	var out []dto.BaseItemDto
	for tvg, progs := range s.schedule(p, ids, now, now.Add(programSearchWindow)) {
		for _, prog := range progs {
			if !prog.Stop.Add(offset).After(now) {
				continue
			}
			if !strings.Contains(strings.ToLower(prog.Title), term) && !strings.Contains(strings.ToLower(prog.SubTitle), term) {
				continue
			}
			for _, nc := range byTvg[tvg] {
				out = append(out, s.programItem(nc.ch, nc.number, prog, offset))
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !timeOf(out[i].StartDate).Equal(timeOf(out[j].StartDate)) {
			return timeOf(out[i].StartDate).Before(timeOf(out[j].StartDate))
		}
		return out[i].ChannelNumber < out[j].ChannelNumber
	})
	if len(out) > maxProgramHits {
		out = out[:maxProgramHits]
	}
	return out
}

// handlePersons serves /Persons: a TMDB search by name (jellyfin-web's
// People search row), the cast of an item (AppearsInItemId), or the
// profile's favourite people.
func (s *Server) handlePersons(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	q := parseItemQuery(r)
	u := s.newUserState(p.Profile.ID)
	var items []dto.BaseItemDto
	// kinds are the person kinds each person has here; people found by
	// search are actors (mediastorm's person search keeps TMDB's acting
	// department), favourites have none known.
	kinds := map[string][]string{}
	switch {
	case q.IsFavorite != nil && *q.IsFavorite:
		items = s.favoriteItems(r.Context(), p, u, refPerson)
	case q.SearchTerm != "":
		items = s.searchPersons(r.Context(), p, q.SearchTerm)
		for _, item := range items {
			kinds[item.ID] = []string{"Actor"}
		}
	case queryValue(r, "AppearsInItemId") != "":
		ref, ok := s.ids.get(queryValue(r, "AppearsInItemId"))
		if ok && s.kidsAllowsRef(r.Context(), p.Profile, ref) {
			var t titleInfo
			switch ref.Kind {
			case refMovie, refSeries:
				t = titleFromRef(ref)
			case refSeason, refEpisode:
				t = seriesInfoFromSeasonRef(ref)
			}
			if t.MediaType != "" {
				for _, person := range s.people(r.Context(), t) {
					if _, listed := kinds[person.ID]; !listed {
						if pref, ok := s.ids.get(person.ID); ok {
							items = append(items, s.personItem(r.Context(), person.ID, pref, false))
						}
					}
					kinds[person.ID] = append(kinds[person.ID], person.Type)
				}
			}
		}
	}
	include, exclude := queryList(r, "PersonTypes"), queryList(r, "ExcludePersonTypes")
	if len(include) > 0 || len(exclude) > 0 {
		kept := items[:0]
		for _, item := range items {
			has := kinds[item.ID]
			if len(has) > 0 && ((len(include) > 0 && !anyFold(has, include)) || anyFold(has, exclude)) {
				continue
			}
			kept = append(kept, item)
		}
		items = kept
	}
	items = s.filterItems(u, itemQuery{NameStarts: q.NameStarts, NameLessThan: q.NameLessThan, itemFilters: itemFilters{NameStartsOrGreater: q.NameStartsOrGreater}}, items)
	for i := range items {
		u.withFavoriteData(&items[i])
	}
	writeJSON(w, http.StatusOK, s.page(items, itemQuery{StartIndex: q.StartIndex, Limit: q.Limit}))
}
