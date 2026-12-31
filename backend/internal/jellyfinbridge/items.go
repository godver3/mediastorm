package jellyfinbridge

import (
	"context"
	"net/http"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/internal/mediaidentity"
	"novastream/models"
)

const refPerson = "person"

// maxIDsPerQuery bounds /Items?Ids= lookups (each may hit metadata).
const maxIDsPerQuery = 200

// itemQuery is the parsed form of /Items query parameters.
type itemQuery struct {
	ParentID     string
	IncludeTypes []string
	ExcludeTypes []string
	Recursive    bool
	SearchTerm   string
	IDs          []string
	Filters      []string
	SortBy       []string
	SortOrder    string
	StartIndex   int
	Limit        int
	NameStarts   string
	NameLessThan string
	Genres       []string
	IsFavorite   *bool
	IsPlayed     *bool
	PersonIDs    []string
	GenreIDs     []string
	StudioIDs    []string
	Studios      []string
	SeriesStatus []string
	Years        []string
	itemFilters
}

func parseItemQuery(r *http.Request) itemQuery {
	q := itemQuery{
		ParentID:     queryValue(r, "ParentId"),
		IncludeTypes: queryList(r, "IncludeItemTypes"),
		ExcludeTypes: queryList(r, "ExcludeItemTypes"),
		SearchTerm:   strings.TrimSpace(queryValue(r, "SearchTerm")),
		IDs:          queryList(r, "Ids"),
		Filters:      queryList(r, "Filters"),
		SortBy:       queryList(r, "SortBy"),
		SortOrder:    strings.Join(queryList(r, "SortOrder"), ","),
		StartIndex:   parseIntDefault(queryValue(r, "StartIndex"), 0),
		Limit:        parseIntDefault(queryValue(r, "Limit"), 0),
		NameStarts:   queryValue(r, "NameStartsWith"),
		NameLessThan: queryValue(r, "NameLessThan"),
		Genres:       splitPipes(queryList(r, "Genres")),
		PersonIDs:    queryList(r, "PersonIds"),
		GenreIDs:     queryList(r, "GenreIds"),
		StudioIDs:    queryList(r, "StudioIds"),
		SeriesStatus: queryList(r, "SeriesStatus"),
		Years:        queryList(r, "Years"),
		Studios:      splitPipes(queryList(r, "Studios")),
		itemFilters:  parseItemFilters(r),
	}
	q.Recursive, _ = queryBool(r, "Recursive")
	if v, ok := queryBool(r, "IsFavorite"); ok {
		q.IsFavorite = &v
	}
	if v, ok := queryBool(r, "IsPlayed"); ok {
		q.IsPlayed = &v
	}
	for _, f := range q.Filters {
		switch strings.ToLower(f) {
		case "isfavorite", "isfavoriteorlikes":
			q.IsFavorite = boolPtr(true)
		case "isplayed":
			q.IsPlayed = boolPtr(true)
		case "isunplayed":
			q.IsPlayed = boolPtr(false)
		}
	}
	if q.StartIndex < 0 {
		q.StartIndex = 0
	}
	if q.Limit < 0 {
		q.Limit = 0
	}
	return q
}

func splitPipes(values []string) []string {
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, "|") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func (q itemQuery) wants(kind string) bool {
	if len(q.ExcludeTypes) > 0 && typeListHas(q.ExcludeTypes, kind) {
		return false
	}
	return len(q.IncludeTypes) == 0 || typeListHas(q.IncludeTypes, kind)
}

// typeListHas reports whether an item type list names kind. Clients ask for
// guide programmes as LiveTvProgram and for channels as LiveTvChannel
// (BaseItemKind), which are items of type Program and TvChannel.
func typeListHas(list []string, kind string) bool {
	return containsFold(list, kind) ||
		(kind == dto.KindProgram && containsFold(list, "LiveTvProgram")) ||
		(kind == dto.KindTvChannel && containsFold(list, "LiveTvChannel"))
}

// onlyChannels reports whether a query asks for the profile's live channels
// and nothing else.
func (q itemQuery) onlyChannels() bool {
	if len(q.IncludeTypes) == 0 || !q.wants(dto.KindTvChannel) || q.Unsupported != "" || q.ParentID != "" ||
		len(q.IDs) > 0 || len(q.PersonIDs) > 0 || len(q.GenreIDs) > 0 || len(q.StudioIDs) > 0 {
		return false
	}
	for _, t := range q.IncludeTypes {
		if !typeListHas([]string{t}, dto.KindTvChannel) {
			return false
		}
	}
	return true
}

// wantsTitles reports whether a query could return movies/series at all.
func (q itemQuery) titleMediaTypes() []string {
	var types []string
	if q.wants(dto.KindMovie) {
		types = append(types, "movie")
	}
	if q.wants(dto.KindSeries) {
		types = append(types, "series")
	}
	return types
}

func (s *Server) handleItems(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	q := parseItemQuery(r)
	var page dto.QueryResult[dto.BaseItemDto]
	if q.onlyChannels() {
		page = s.queryChannels(r, p, q)
	} else {
		page = s.page(s.queryItems(r.Context(), p, q), q)
	}
	if wantsTrickplay(r) {
		s.withTrickplay(p, page.Items)
	}
	s.withStreamDetails(p, page.Items)
	withPlayableSources(page.Items)
	writeJSON(w, http.StatusOK, page)
}

// queryItems answers an /Items query (before sorting and paging).
func (s *Server) queryItems(ctx context.Context, p *principal, q itemQuery) []dto.BaseItemDto {
	u := s.newUserState(p.Profile.ID)
	if q.Unsupported != "" {
		return nil // a filter nothing can be shown to match
	}
	if len(q.GenreIDs) > 0 {
		names := s.resolveGenreIDs(q.GenreIDs)
		if len(names) == 0 {
			return nil
		}
		q.Genres = append(q.Genres, names...)
	}
	if len(q.StudioIDs) > 0 {
		if q.Studios = s.resolveStudioIDs(q.StudioIDs); len(q.Studios) == 0 {
			return nil
		}
	}
	if len(q.PersonIDs) > 0 {
		return s.filterItems(u, q, s.personTitles(ctx, p, u, q))
	}

	if len(q.IDs) > 0 {
		if len(q.IDs) > maxIDsPerQuery {
			q.IDs = q.IDs[:maxIDsPerQuery]
		}
		var out []dto.BaseItemDto
		for _, id := range q.IDs {
			if item, ok := s.itemByID(ctx, p, u, s.itemIDOf(id), false); ok {
				if itemID, isVersion := s.versionItem(id); isVersion && itemID == item.ID {
					asVersion(&item, normalizeID(id))
				}
				out = append(out, item)
			}
		}
		return out
	}

	if q.ParentID != "" {
		return s.filterItems(u, q, s.childrenOf(ctx, p, u, q))
	}

	if q.SearchTerm != "" {
		var out []dto.BaseItemDto
		for _, mt := range q.titleMediaTypes() {
			for _, t := range s.searchTitles(ctx, p.Profile, q.SearchTerm, mt) {
				out = append(out, s.titleItem(u, t))
			}
		}
		if q.wants(dto.KindTvChannel) && len(q.IncludeTypes) > 0 {
			out = append(out, s.searchChannels(ctx, p, q.SearchTerm)...)
		}
		out = append(out, s.searchOthers(ctx, p, u, q)...)
		return s.filterItems(u, q, out)
	}

	// Library-wide queries without a parent: favorites, collections, or every
	// curated title of the requested types.
	var out []dto.BaseItemDto
	if q.wants(dto.KindBoxSet) && len(q.IncludeTypes) > 0 {
		out = append(out, s.listFolders(p.Profile)...)
	}
	// The clients' "Add to playlist" dialogs list playlists this way.
	if containsFold(q.IncludeTypes, kindPlaylist) {
		out = append(out, s.playlistFolders(p.Profile)...)
	}
	if q.IsFavorite != nil && *q.IsFavorite {
		if s.deps.Watchlist != nil {
			if wl, err := s.deps.Watchlist.List(p.Profile.ID); err == nil {
				var titles []titleInfo
				for _, wi := range wl {
					if t := titleFromWatchlist(wi); q.wants(kindForMediaType(t.MediaType)) {
						titles = append(titles, t)
					}
				}
				for _, t := range s.filterForProfile(ctx, p.Profile, titles) {
					out = append(out, s.titleItem(u, t))
				}
			}
		}
		// Favourites the bridge keeps (favorites.go): episodes and seasons
		// like any item, people, studios and genres when asked for by type.
		var kinds []string
		for _, k := range [][2]string{{dto.KindEpisode, refEpisode}, {dto.KindSeason, refSeason}} {
			if q.wants(k[0]) {
				kinds = append(kinds, k[1])
			}
		}
		for _, k := range [][2]string{{kindPerson, refPerson}, {"Studio", refStudio}, {"Genre", refGenre}} {
			if typeListHas(q.IncludeTypes, k[0]) {
				kinds = append(kinds, k[1])
			}
		}
		if len(kinds) > 0 {
			out = append(out, s.favoriteItems(ctx, p, u, kinds...)...)
		}
		return s.filterItems(u, q, out)
	}
	for _, mt := range q.titleMediaTypes() {
		if len(q.IncludeTypes) == 0 {
			break // an unfiltered, parentless query would be "everything"; stay empty
		}
		view := viewMovies
		if mt == "series" {
			view = viewShows
		}
		for _, t := range s.viewTitles(ctx, p.Profile, view) {
			out = append(out, s.titleItem(u, t))
		}
	}
	return s.filterItems(u, q, out)
}

func kindForMediaType(mt string) string {
	if mt == "series" {
		return dto.KindSeries
	}
	return dto.KindMovie
}

// childrenOf lists the direct (or recursive) children of q.ParentID.
func (s *Server) childrenOf(ctx context.Context, p *principal, u *userState, q itemQuery) []dto.BaseItemDto {
	ref, ok := s.ids.get(q.ParentID)
	if !ok {
		return nil
	}
	switch ref.Kind {
	case refView:
		if ref.Ctx.ProfileID != p.Profile.ID {
			return nil
		}
		switch ref.Ctx.ViewKey {
		case viewLists:
			if q.Recursive && (q.wants(dto.KindMovie) || q.wants(dto.KindSeries)) && !q.wants(dto.KindBoxSet) {
				var out []dto.BaseItemDto
				for _, list := range s.listFolders(p.Profile) {
					if lref, ok := s.ids.get(list.ID); ok {
						for _, t := range s.listTitles(p.Profile, lref.Ctx.Extra) {
							out = append(out, s.titleItem(u, t))
						}
					}
				}
				return out
			}
			return s.listFolders(p.Profile)
		case viewLiveTV:
			// Searching within Live TV finds channels and programmes.
			if q.SearchTerm != "" {
				return append(s.searchChannels(ctx, p, q.SearchTerm), s.searchPrograms(ctx, p, q.SearchTerm)...)
			}
			return s.channelItems(ctx, p, true)
		case viewRecordings:
			term := strings.ToLower(strings.TrimSpace(q.SearchTerm))
			return s.recordingItems(ctx, p, func(_ models.Recording, item dto.BaseItemDto) bool {
				return term == "" || strings.Contains(strings.ToLower(item.Name), term)
			})
		default:
			if libraryID, ok := strings.CutPrefix(ref.Ctx.ViewKey, localViewPrefix); ok {
				items := s.localViewChildren(ctx, p, u, libraryID)
				if q.Recursive && containsFold(q.IncludeTypes, dto.KindEpisode) {
					var eps []dto.BaseItemDto
					for _, g := range s.localLibraryGroups(ctx, p, libraryID) {
						eps = append(eps, s.localEpisodeItems(u, libraryID, g, -1, p.onePerEpisode)...)
					}
					return eps
				}
				return items
			}
			// Clients that search per library (Plezy) send the library as
			// ParentId; the movie and show libraries search the whole
			// catalog, as a search without a library does.
			if mediaType := catalogSearchType(ref.Ctx.ViewKey); q.SearchTerm != "" && mediaType != "" {
				titles := s.searchTitles(ctx, p.Profile, q.SearchTerm, mediaType)
				out := make([]dto.BaseItemDto, 0, len(titles))
				for _, t := range titles {
					out = append(out, s.titleItem(u, t))
				}
				return out
			}
			titles := s.viewTitles(ctx, p.Profile, ref.Ctx.ViewKey)
			if q.SearchTerm != "" {
				titles = filterTitlesByName(titles, q.SearchTerm)
			}
			out := make([]dto.BaseItemDto, 0, len(titles))
			for _, t := range titles {
				out = append(out, s.titleItem(u, t))
			}
			return out
		}
	case refList:
		if ref.Ctx.ProfileID != p.Profile.ID {
			return nil
		}
		titles := s.listTitles(p.Profile, ref.Ctx.Extra)
		out := make([]dto.BaseItemDto, 0, len(titles))
		for _, t := range titles {
			out = append(out, s.titleItem(u, t))
		}
		if q.expandsSeries() {
			return s.withSeriesEpisodes(ctx, u, out)
		}
		return out
	case refSeries:
		series := s.seriesRefFrom(titleFromRef(ref))
		if q.Recursive || containsFold(q.IncludeTypes, dto.KindEpisode) {
			return s.seriesEpisodes(ctx, u, series, -1)
		}
		return s.seriesSeasons(ctx, u, series)
	case refSeason:
		series := s.seriesRefFrom(s.seriesWithArtwork(seriesInfoFromSeasonRef(ref)))
		series.Ordering = seasonOrdering(ref.Ctx.SeasonOrdering)
		return s.seriesEpisodes(ctx, u, series, ref.Ctx.Season)
	case refLocalSeries:
		g, ok := s.findLocalGroup(ctx, p, ref.Ctx.Extra, ref.Ctx.ViewKey)
		if !ok {
			return nil
		}
		if q.Recursive || containsFold(q.IncludeTypes, dto.KindEpisode) {
			return s.localEpisodeItems(u, ref.Ctx.Extra, g, -1, p.onePerEpisode)
		}
		return s.localSeasonItems(u, ref.Ctx.Extra, g, p.onePerEpisode)
	case refLocalSeason:
		if g, ok := s.findLocalGroup(ctx, p, ref.Ctx.Extra, ref.Ctx.ViewKey); ok {
			return s.localEpisodeItems(u, ref.Ctx.Extra, g, ref.Ctx.Season, p.onePerEpisode)
		}
	}
	return nil
}

// catalogSearchType is the catalog media type a library searches ("" for
// libraries that only search their own titles).
func catalogSearchType(viewKey string) string {
	switch viewKey {
	case viewMovies:
		return "movie"
	case viewShows:
		return "series"
	}
	return ""
}

func filterTitlesByName(titles []titleInfo, term string) []titleInfo {
	term = strings.ToLower(term)
	var out []titleInfo
	for _, t := range titles {
		if strings.Contains(strings.ToLower(t.Name), term) {
			out = append(out, t)
		}
	}
	return out
}

// seriesInfoFromSeasonRef rebuilds the parent series from a season/episode ref.
func seriesInfoFromSeasonRef(ref itemRef) titleInfo {
	name := ref.Ctx.SeriesName
	if name == "" {
		name = ref.Ctx.Name
	}
	// The series identity is encoded in the ref's own source.
	id, ext := ref.Ctx.TitleID, ref.Ctx.ExternalIDs
	seriesSource := ""
	switch ref.Kind {
	case refSeason:
		if i := strings.Index(ref.Source, "/s"); i > 0 {
			seriesSource = ref.Source[:i]
		}
	case refEpisode:
		if series, _, _, ok := mediaidentity.ParseEpisodeID(ref.Source); ok {
			seriesSource = series
		}
	}
	if seriesSource != "" {
		id = seriesSource
		ext = mediaidentity.MergeExternalIDs(externalIDsFromSource("series", seriesSource), ext)
	}
	return titleInfo{
		MediaType:   "series",
		ID:          id,
		Name:        name,
		Year:        ref.Ctx.Year,
		ExternalIDs: titleLevelIDs(ext),
		// A child's own poster may be a season cover or episode still.
		// Legacy refs without SeriesPoster recover it via seriesWithArtwork.
		Poster:   ref.Ctx.SeriesPoster,
		Backdrop: ref.Ctx.Backdrop,
		Logo:     ref.Ctx.Logo,
	}
}

// seriesWithArtwork restores series artwork from its own ref when a
// season/episode ref only carried the episode still.
func (s *Server) seriesWithArtwork(t titleInfo) titleInfo {
	if ref, ok := s.ids.get(deriveID(refSeries, t.source())); ok {
		stored := titleFromRef(ref)
		t.Poster = firstNonEmpty(stored.Poster, t.Poster)
		t.Backdrop = firstNonEmpty(stored.Backdrop, t.Backdrop)
		t.Logo = firstNonEmpty(stored.Logo, t.Logo)
		t.Name = firstNonEmpty(stored.Name, t.Name)
	}
	return t
}

func (s *Server) seriesSeasons(ctx context.Context, u *userState, series seriesRef) []dto.BaseItemDto {
	details, err := s.seriesDetails(ctx, series.Info, series.Ordering)
	if err != nil || details == nil {
		return nil
	}
	s.noteSeasons(series, details)
	series = s.refreshSeries(series, details.Title)
	var out []dto.BaseItemDto
	for _, season := range details.Seasons {
		if len(airedEpisodes(season.Episodes)) == 0 {
			continue
		}
		out = append(out, s.seasonItem(u, series, season))
	}
	return out
}
