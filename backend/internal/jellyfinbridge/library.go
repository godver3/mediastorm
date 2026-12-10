package jellyfinbridge

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// refYear is a production year (source "year:2010"), Jellyfin's Year item.
const refYear = "year"

// --- ancestors -----------------------------------------------------------

// handleAncestors serves /Items/{id}/Ancestors: the item's parents up to the
// user's root folder, through the library it belongs to (jellyfin-web marks
// the active library in its navigation by it).
func (s *Server) handleAncestors(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	u := s.newUserState(p.Profile.ID)
	item, ok := s.itemByID(r.Context(), p, u, s.itemIDOf(pathVar(r, "id")), false)
	if !ok {
		writeError(w, http.StatusNotFound, "Item not found")
		return
	}
	writeJSON(w, http.StatusOK, s.ancestors(r.Context(), p, u, item))
}

func (s *Server) ancestors(ctx context.Context, p *principal, u *userState, item dto.BaseItemDto) []dto.BaseItemDto {
	out := []dto.BaseItemDto{}
	if item.Type == "UserRootFolder" {
		return out
	}
	top := item
	// Seasons and episodes name their parents; three levels at most
	// (episode, season, series).
	for i := 0; i < 3 && top.ParentID != "" && top.ParentID != top.ID; i++ {
		parent, ok := s.itemByID(ctx, p, u, top.ParentID, false)
		if !ok {
			break
		}
		out = append(out, parent)
		top = parent
	}
	if ref, ok := s.ids.get(top.ID); ok && ref.Kind != refView {
		if view, ok := s.libraryOf(ctx, p, ref); ok {
			out = append(out, view)
		}
	}
	return append(out, s.userRootFolder(p))
}

// libraryOf is the view a top-level item is listed in.
func (s *Server) libraryOf(ctx context.Context, p *principal, ref itemRef) (dto.BaseItemDto, bool) {
	var key string
	switch ref.Kind {
	case refMovie:
		key = viewMovies
	case refSeries:
		key = viewShows
	case refList:
		key = viewLists
	case refChannel, refProgram:
		key = viewLiveTV
	case refRecording:
		key = viewRecordings
	case refLocal, refLocalSeries:
		key = localViewPrefix + ref.Ctx.Extra
	default:
		return dto.BaseItemDto{}, false
	}
	defs := s.viewDefs(p.Profile)
	if strings.HasPrefix(key, localViewPrefix) {
		defs = localViewDefs(s.localLibraries(ctx, p))
	}
	for _, def := range defs {
		if def.Key == key {
			return s.viewItem(p.Profile, def), true
		}
	}
	return dto.BaseItemDto{}, false
}

// --- item counts ---------------------------------------------------------

// itemCounts is Jellyfin's ItemCounts; every field is a number, never
// absent.
type itemCounts struct {
	MovieCount      int
	SeriesCount     int
	EpisodeCount    int
	ArtistCount     int
	ProgramCount    int
	TrailerCount    int
	SongCount       int
	AlbumCount      int
	MusicVideoCount int
	BoxSetCount     int
	BookCount       int
	ItemCount       int
}

// handleItemCounts serves /Items/Counts: the profile's movies, shows and
// collections (IsFavorite counts favourites only).
func (s *Server) handleItemCounts(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	favorites, _ := queryBool(r, "IsFavorite")
	counts := s.libraryCounts(r.Context(), p, func(item dto.BaseItemDto) bool {
		return !favorites || (item.UserData != nil && item.UserData.IsFavorite)
	})
	out := itemCounts{MovieCount: counts.movies, SeriesCount: counts.series}
	if !favorites {
		out.BoxSetCount = len(s.listFolders(p.Profile))
	}
	out.ItemCount = out.MovieCount + out.SeriesCount + out.BoxSetCount
	writeJSON(w, http.StatusOK, out)
}

// --- recommendations -----------------------------------------------------

const (
	recommendationCategories = 5
	recommendationItems      = 8
	maxRecommendationSources = 10
)

type recommendation struct {
	Items              []dto.BaseItemDto
	RecommendationType string
	BaselineItemName   string
	CategoryID         string `json:"CategoryId"`
}

// handleMovieRecommendations serves /Movies/Recommendations (jellyfin-web's
// Suggestions tab): TMDB titles similar to the movies watched last ("Because
// you watched"), then to the favourite movies ("Because you like").
func (s *Server) handleMovieRecommendations(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	categories := parseIntDefault(queryValue(r, "CategoryLimit"), recommendationCategories)
	limit := parseIntDefault(queryValue(r, "ItemLimit"), recommendationItems)
	if categories <= 0 || categories > 20 {
		categories = recommendationCategories
	}
	if limit <= 0 || limit > 50 {
		limit = recommendationItems
	}
	out := []recommendation{}
	if s.deps.Metadata == nil || isCuratedKidsProfile(p.Profile) {
		writeJSON(w, http.StatusOK, out)
		return
	}
	u := s.newUserState(p.Profile.ID)
	type source struct {
		t    titleInfo
		kind string
	}
	var sources []source
	seen := map[string]bool{}
	add := func(t titleInfo, kind string) {
		if t.MediaType != "movie" || t.Name == "" || seen[t.key()] || len(sources) >= maxRecommendationSources {
			return
		}
		seen[t.key()] = true
		sources = append(sources, source{t, kind})
	}
	for _, t := range s.recentlyWatchedMovies(p) {
		add(t, "SimilarToRecentlyPlayed")
	}
	if s.deps.Watchlist != nil {
		if wl, err := s.deps.Watchlist.List(p.Profile.ID); err == nil {
			sort.SliceStable(wl, func(i, j int) bool { return wl[i].AddedAt.After(wl[j].AddedAt) })
			for _, wi := range wl {
				add(titleFromWatchlist(wi), "SimilarToLikedItem")
			}
		}
	}
	for _, src := range s.filterForProfile(r.Context(), p.Profile, titlesOf(sources, func(x source) titleInfo { return x.t })) {
		if len(out) >= categories {
			break
		}
		var items []dto.BaseItemDto
		for _, t := range s.similarTitles(r.Context(), p, src, limit*2) {
			item := s.titleItem(u, t)
			if item.UserData != nil && item.UserData.Played {
				continue // suggestions are for something new
			}
			if items = append(items, item); len(items) >= limit {
				break
			}
		}
		if len(items) == 0 {
			continue
		}
		kind := "SimilarToRecentlyPlayed"
		for _, x := range sources {
			if x.t.key() == src.key() {
				kind = x.kind
			}
		}
		base := s.titleItem(u, src)
		out = append(out, recommendation{Items: items, RecommendationType: kind, BaselineItemName: src.Name, CategoryID: base.ID})
	}
	writeJSON(w, http.StatusOK, out)
}

func titlesOf[T any](in []T, get func(T) titleInfo) []titleInfo {
	out := make([]titleInfo, len(in))
	for i, x := range in {
		out[i] = get(x)
	}
	return out
}

// recentlyWatchedMovies lists the profile's watched and started movies, the
// latest first.
func (s *Server) recentlyWatchedMovies(p *principal) []titleInfo {
	if s.deps.History == nil {
		return nil
	}
	type entry struct {
		t  titleInfo
		at time.Time
	}
	var entries []entry
	if rows, err := s.deps.History.ListWatchHistory(p.Profile.ID); err == nil {
		for _, h := range rows {
			if h.Watched && normalizeMediaType(h.MediaType) == "movie" {
				entries = append(entries, entry{titleInfo{MediaType: "movie", ID: h.ItemID, Name: h.Name, Year: h.Year, ExternalIDs: h.ExternalIDs}, h.WatchedAt})
			}
		}
	}
	if rows, err := s.deps.History.ListPlaybackProgress(p.Profile.ID); err == nil {
		for _, row := range rows {
			if progressMediaType(row.MediaType) == "movie" {
				entries = append(entries, entry{titleInfo{MediaType: "movie", ID: row.ItemID, Name: row.MovieName, Year: row.Year, ExternalIDs: row.ExternalIDs}, row.UpdatedAt})
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].at.After(entries[j].at) })
	out := make([]titleInfo, len(entries))
	for i, e := range entries {
		out[i] = e.t
	}
	return out
}

// --- search hints --------------------------------------------------------

type searchHint struct {
	ItemID                  string     `json:"ItemId"`
	ID                      string     `json:"Id"`
	Name                    string     `json:"Name"`
	MatchedTerm             string     `json:"MatchedTerm,omitempty"`
	IndexNumber             *int       `json:"IndexNumber,omitempty"`
	ParentIndexNumber       *int       `json:"ParentIndexNumber,omitempty"`
	ProductionYear          *int       `json:"ProductionYear,omitempty"`
	PrimaryImageTag         string     `json:"PrimaryImageTag,omitempty"`
	ThumbImageTag           string     `json:"ThumbImageTag,omitempty"`
	ThumbImageItemID        string     `json:"ThumbImageItemId,omitempty"`
	BackdropImageTag        string     `json:"BackdropImageTag,omitempty"`
	BackdropImageItemID     string     `json:"BackdropImageItemId,omitempty"`
	Type                    string     `json:"Type"`
	IsFolder                *bool      `json:"IsFolder,omitempty"`
	RunTimeTicks            *int64     `json:"RunTimeTicks,omitempty"`
	MediaType               string     `json:"MediaType"`
	StartDate               *time.Time `json:"StartDate,omitempty"`
	EndDate                 *time.Time `json:"EndDate,omitempty"`
	Series                  string     `json:"Series,omitempty"`
	Status                  string     `json:"Status,omitempty"`
	ChannelID               string     `json:"ChannelId,omitempty"`
	ChannelName             string     `json:"ChannelName,omitempty"`
	PrimaryImageAspectRatio *float64   `json:"PrimaryImageAspectRatio,omitempty"`
	Artists                 []string   `json:"Artists"`
}

// handleSearchHints serves /Search/Hints, the search of older clients: the
// same search as /Items, as hints.
func (s *Server) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	q := parseItemQuery(r)
	hints := []searchHint{}
	if q.SearchTerm == "" {
		writeJSON(w, http.StatusOK, map[string]any{"SearchHints": hints, "TotalRecordCount": 0})
		return
	}
	if len(q.IncludeTypes) == 0 {
		if media, ok := queryBool(r, "IncludeMedia"); !ok || media {
			q.IncludeTypes = []string{dto.KindMovie, dto.KindSeries, dto.KindEpisode, dto.KindBoxSet, dto.KindTvChannel}
		}
		if people, ok := queryBool(r, "IncludePeople"); !ok || people {
			q.IncludeTypes = append(q.IncludeTypes, kindPerson)
		}
		if len(q.IncludeTypes) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"SearchHints": hints, "TotalRecordCount": 0})
			return
		}
	}
	q.Recursive = true
	page := s.page(s.queryItems(r.Context(), p, q), q)
	for _, item := range page.Items {
		hint := searchHint{
			ItemID: item.ID, ID: item.ID, Name: item.Name, MatchedTerm: q.SearchTerm,
			IndexNumber: item.IndexNumber, ParentIndexNumber: item.ParentIndexNumber, ProductionYear: item.ProductionYear,
			PrimaryImageTag: item.ImageTags[dto.ImagePrimary], Type: item.Type, IsFolder: item.IsFolder,
			RunTimeTicks: item.RunTimeTicks, MediaType: firstNonEmpty(item.MediaType, dto.MediaTypeUnknown),
			StartDate: item.StartDate, EndDate: item.EndDate, Series: item.SeriesName, Status: item.Status,
			ChannelID: item.ChannelID, ChannelName: item.ChannelName, PrimaryImageAspectRatio: item.PrimaryImageAspectRatio,
			Artists: []string{},
		}
		if tag := item.ImageTags[dto.ImageThumb]; tag != "" {
			hint.ThumbImageTag, hint.ThumbImageItemID = tag, item.ID
		}
		if len(item.BackdropImageTags) > 0 {
			hint.BackdropImageTag, hint.BackdropImageItemID = item.BackdropImageTags[0], item.ID
		} else if len(item.ParentBackdropImageTags) > 0 {
			hint.BackdropImageTag, hint.BackdropImageItemID = item.ParentBackdropImageTags[0], item.ParentBackdropItemID
		}
		hints = append(hints, hint)
	}
	writeJSON(w, http.StatusOK, map[string]any{"SearchHints": hints, "TotalRecordCount": page.TotalRecordCount})
}

// --- items by name -------------------------------------------------------

// nameFromPath reads a {name} path segment; the bridge lowercases paths, so
// names match case-insensitively.
func nameFromPath(r *http.Request) string {
	name := pathVar(r, "name")
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	return strings.TrimSpace(name)
}

// handleGenreByName serves /Genres/{name} for genres the library has shown.
func (s *Server) handleGenreByName(w http.ResponseWriter, r *http.Request) {
	s.itemByNameKey(w, r, deriveID(refGenre, "genre:"+strings.ToLower(nameFromPath(r))), "Genre not found")
}

// handleStudioByName serves /Studios/{name} for studios the library has
// shown.
func (s *Server) handleStudioByName(w http.ResponseWriter, r *http.Request) {
	s.itemByNameKey(w, r, deriveID(refStudio, "studio:"+strings.ToLower(nameFromPath(r))), "Studio not found")
}

func (s *Server) itemByNameKey(w http.ResponseWriter, r *http.Request, id, notFound string) {
	p := principalFrom(r)
	if _, known := s.ids.get(id); known {
		if item, ok := s.itemByID(r.Context(), p, s.newUserState(p.Profile.ID), id, true); ok {
			writeJSON(w, http.StatusOK, item)
			return
		}
	}
	writeError(w, http.StatusNotFound, notFound)
}

// handlePersonByName serves /Persons/{name}: the TMDB person of exactly
// that name.
func (s *Server) handlePersonByName(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	name := nameFromPath(r)
	for _, person := range s.searchPersons(r.Context(), p, name) {
		if strings.EqualFold(person.Name, name) {
			if ref, ok := s.ids.get(person.ID); ok {
				writeJSON(w, http.StatusOK, s.personItem(r.Context(), person.ID, ref, true))
				return
			}
		}
	}
	writeError(w, http.StatusNotFound, "Person not found")
}

// --- years ---------------------------------------------------------------

func (s *Server) yearID(year int) string {
	return s.ids.put(refYear, "year:"+strconv.Itoa(year), refContext{Name: strconv.Itoa(year), Year: year})
}

func (s *Server) yearItem(id string, year int) dto.BaseItemDto {
	return dto.BaseItemDto{
		Name: strconv.Itoa(year), ServerID: s.serverID, ID: normalizeID(id), Type: "Year",
		IsFolder: boolPtr(true), LocationType: dto.LocationFileSystem, SortName: strconv.Itoa(year),
		ProductionYear: intPtr(year), MediaType: dto.MediaTypeUnknown,
	}
}

// handleYears serves /Years: the production years of the library's titles.
func (s *Server) handleYears(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	q := parseItemQuery(r)
	source := itemQuery{ParentID: q.ParentID, IncludeTypes: q.IncludeTypes, ExcludeTypes: q.ExcludeTypes, Recursive: true, itemFilters: itemFilters{MediaTypes: q.MediaTypes}}
	if source.ParentID == "" && len(source.IncludeTypes) == 0 {
		source.IncludeTypes = []string{dto.KindMovie, dto.KindSeries}
	}
	counts := map[int]int{}
	for _, item := range s.queryItems(r.Context(), p, source) {
		if item.ProductionYear != nil && *item.ProductionYear > 0 {
			counts[*item.ProductionYear]++
		}
	}
	items := make([]dto.BaseItemDto, 0, len(counts))
	for year, n := range counts {
		item := s.yearItem(s.yearID(year), year)
		item.ChildCount = intPtr(n)
		items = append(items, item)
	}
	desc := strings.HasPrefix(strings.ToLower(q.SortOrder), "desc")
	sort.Slice(items, func(i, j int) bool {
		if desc {
			return *items[i].ProductionYear > *items[j].ProductionYear
		}
		return *items[i].ProductionYear < *items[j].ProductionYear
	})
	writeJSON(w, http.StatusOK, s.page(items, itemQuery{StartIndex: q.StartIndex, Limit: q.Limit}))
}

// handleYear serves /Years/{year}.
func (s *Server) handleYear(w http.ResponseWriter, r *http.Request) {
	year, err := strconv.Atoi(pathVar(r, "year"))
	if err != nil || year <= 0 || year > 9999 {
		writeError(w, http.StatusNotFound, "Year not found")
		return
	}
	writeJSON(w, http.StatusOK, s.yearItem(s.yearID(year), year))
}

// --- playlists -----------------------------------------------------------

// handlePlaylistMove serves POST /Playlists/{id}/Items/{itemId}/Move/{index}.
// mediastorm's lists keep no order of their own, so moving is accepted and
// changes nothing (jellyfin-web otherwise shows an error).
func (s *Server) handlePlaylistMove(w http.ResponseWriter, r *http.Request) {
	if _, own := s.ownList(principalFrom(r), pathVar(r, "id")); !own {
		writeError(w, http.StatusNotFound, "Playlist not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
