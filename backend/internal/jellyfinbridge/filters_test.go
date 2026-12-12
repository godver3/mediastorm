package jellyfinbridge

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// browseMetadata is fakeMetadata with richer data for the browse tests:
// trending titles with certifications and networks, and a series with a
// special.
type browseMetadata struct{ fakeMetadata }

func (browseMetadata) Trending(_ context.Context, mediaType string) ([]models.TrendingItem, error) {
	if mediaType == "series" {
		return []models.TrendingItem{
			{Rank: 1, Title: models.Title{ID: "tmdb:tv:1399", Name: "Game of Thrones", MediaType: "series", TMDBID: 1399, Network: "HBO", Certification: "TV-MA", Genres: []string{"Drama"}}},
			{Rank: 2, Title: models.Title{ID: "tmdb:tv:66732", Name: "Stranger Things", MediaType: "series", TMDBID: 66732, Network: "Netflix", Certification: "TV-14", Genres: []string{"Drama", "Mystery"}}},
		}, nil
	}
	return []models.TrendingItem{
		{Rank: 1, Title: models.Title{ID: "tmdb:movie:27205", Name: "Inception", MediaType: "movie", TMDBID: 27205, Certification: "PG-13", Genres: []string{"Action"}, Year: 2010,
			Ratings: []models.Rating{{Source: "imdb", Value: 8.8, Max: 10}}}},
		{Rank: 2, Title: models.Title{ID: "tmdb:movie:603", Name: "The Matrix", MediaType: "movie", TMDBID: 603, Certification: "R", Genres: []string{"Action", "Science Fiction"}, Year: 1999,
			Ratings: []models.Rating{{Source: "imdb", Value: 7, Max: 10}}}},
	}, nil
}

func (browseMetadata) SeriesDetails(ctx context.Context, q models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	details, _ := fakeMetadata{}.SeriesDetails(ctx, q)
	details.Seasons = append([]models.SeriesSeason{{
		Number: 0, Name: "Specials", EpisodeCount: 1,
		Episodes: []models.SeriesEpisode{{SeasonNumber: 0, EpisodeNumber: 1, Name: "Making Of", AiredDate: "2011-03-01"}},
	}}, details.Seasons...)
	return details, nil
}

func browseHarness(t *testing.T) (*harness, string) {
	t.Helper()
	h := newHarness(t, config.JellyfinBridgeSettings{})
	h.srv.deps.Metadata = browseMetadata{}
	return h, h.login("Living Room", "alice-pass")
}

func viewNamed(t *testing.T, h *harness, tok, name string) string {
	t.Helper()
	views := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/UserViews", tok, nil))
	for _, v := range views.Items {
		if v.Name == name {
			return v.ID
		}
	}
	t.Fatalf("no view %q", name)
	return ""
}

func itemNames(items []dto.BaseItemDto) []string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.Name
	}
	return names
}

// /Items/Filters is the legacy shape (genre names); /Items/Filters2 has
// name/ID pairs whose IDs /Items?GenreIds= resolves.
func TestItemFiltersLegacyAndFilters2(t *testing.T) {
	h, tok := browseHarness(t)
	trending := viewNamed(t, h, tok, "Trending Movies")

	legacy := decode[map[string]any](t, h.do(http.MethodGet, "/Items/Filters?ParentId="+trending, tok, nil))
	genres, ok := legacy["Genres"].([]any)
	if !ok || len(genres) != 2 || genres[0] != "Action" || genres[1] != "Science Fiction" {
		t.Fatalf("legacy genres = %#v", legacy["Genres"])
	}
	if ratings := legacy["OfficialRatings"].([]any); len(ratings) != 2 || ratings[0] != "PG-13" || ratings[1] != "R" {
		t.Fatalf("official ratings = %#v", legacy["OfficialRatings"])
	}
	if years := legacy["Years"].([]any); len(years) != 2 {
		t.Fatalf("years = %#v", legacy["Years"])
	}

	type pair struct{ Name, Id string }
	filters2 := decode[struct {
		Genres            []pair
		Tags              []string
		AudioLanguages    []any
		SubtitleLanguages []any
	}](t, h.do(http.MethodGet, "/Items/Filters2?ParentId="+trending, tok, nil))
	if len(filters2.Genres) != 2 || filters2.Genres[1].Name != "Science Fiction" || filters2.Tags == nil || filters2.AudioLanguages == nil {
		t.Fatalf("filters2 = %+v", filters2)
	}
	scifi := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+trending+"&GenreIds="+filters2.Genres[1].Id, tok, nil))
	if scifi.TotalRecordCount != 1 || scifi.Items[0].Name != "The Matrix" {
		t.Fatalf("genre id from Filters2 = %v", itemNames(scifi.Items))
	}
	// The legacy genre names filter too (jellyfin-web's filter dialog).
	action := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+trending+"&Genres=Action&OfficialRatings=R", tok, nil))
	if action.TotalRecordCount != 1 || action.Items[0].Name != "The Matrix" {
		t.Fatalf("genres + official ratings = %v", itemNames(action.Items))
	}
}

func TestItemsMediaTypeAndFolderFilters(t *testing.T) {
	h, tok := browseHarness(t)
	trending := viewNamed(t, h, tok, "Trending Movies")
	get := func(query string) []string {
		t.Helper()
		return itemNames(decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?"+query, tok, nil)).Items)
	}
	// jellyfin-web's "Videos" search row: series are no videos.
	if got := get("SearchTerm=matrix&MediaTypes=Video"); len(got) != 1 || got[0] != "The Matrix" {
		t.Fatalf("MediaTypes=Video search = %v", got)
	}
	if got := get("SearchTerm=matrix&Filters=IsFolder"); len(got) != 1 || got[0] != "Game of Thrones matrix" {
		t.Fatalf("IsFolder search = %v", got)
	}
	if got := get("SearchTerm=matrix&Filters=IsNotFolder"); len(got) != 1 || got[0] != "The Matrix" {
		t.Fatalf("IsNotFolder search = %v", got)
	}
	if got := get("ParentId=" + trending + "&MinCommunityRating=8"); len(got) != 1 || got[0] != "Inception" {
		t.Fatalf("MinCommunityRating = %v", got)
	}
	if got := get("ParentId=" + trending + "&MinPremiereDate=2005-01-01"); len(got) != 1 || got[0] != "Inception" {
		t.Fatalf("MinPremiereDate = %v", got)
	}
	if got := get("ParentId=" + trending + "&ExcludeItemIds=" + deriveID(refMovie, "tmdb:movie:27205")); len(got) != 1 || got[0] != "The Matrix" {
		t.Fatalf("ExcludeItemIds = %v", got)
	}
	// Filters the bridge has no data for match nothing instead of everything;
	// asking for items without extras matches everything.
	for _, query := range []string{"IsHD=true", "Is4K=false", "HasSubtitles=true", "Tags=x", "Filters=Likes", "HasThemeSong=true", "IsMissing=true"} {
		if got := get("ParentId=" + trending + "&" + query); len(got) != 0 {
			t.Fatalf("%s = %v, want nothing", query, got)
		}
	}
	if got := get("ParentId=" + trending + "&HasThemeSong=false&IsMissing=false&ExcludeLocationTypes=Virtual"); len(got) != 2 {
		t.Fatalf("negative filters = %v", got)
	}
}

func TestSortItemsMultipleKeys(t *testing.T) {
	year := func(y int) *int { return &y }
	items := []dto.BaseItemDto{
		{Name: "B", SortName: "b", ProductionYear: year(2001)},
		{Name: "A", SortName: "a", ProductionYear: year(2001)},
		{Name: "C", SortName: "c", ProductionYear: year(1999)},
	}
	sortItems(items, []string{"ProductionYear", "SortName"}, "Descending,Ascending")
	if got := itemNames(items); got[0] != "A" || got[1] != "B" || got[2] != "C" {
		t.Fatalf("year desc, name asc = %v", got)
	}
	// Keys past the order list take its first entry.
	sortItems(items, []string{"ProductionYear", "SortName"}, "Descending")
	if got := itemNames(items); got[0] != "B" || got[1] != "A" || got[2] != "C" {
		t.Fatalf("year desc, name desc = %v", got)
	}
	played := func(d time.Time, n int) *dto.UserItemData { return &dto.UserItemData{LastPlayedDate: &d, PlayCount: n} }
	now := time.Now()
	items = []dto.BaseItemDto{
		{Name: "old", UserData: played(now.Add(-time.Hour), 1)},
		{Name: "never"},
		{Name: "new", UserData: played(now, 2)},
	}
	sortItems(items, []string{"DatePlayed"}, "Descending")
	if got := itemNames(items); got[0] != "new" || got[2] != "never" {
		t.Fatalf("date played = %v", got)
	}
	sortItems(items, []string{"PlayCount"}, "")
	if got := itemNames(items); got[0] != "never" || got[2] != "new" {
		t.Fatalf("play count = %v", got)
	}
}

// A title watched without playback through mediastorm (marked, synced from
// Trakt) reports its watch date as LastPlayedDate.
func TestLastPlayedDateFromWatchHistory(t *testing.T) {
	h, tok := browseHarness(t)
	watchedAt := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	h.history.watched = []models.WatchHistoryItem{{MediaType: "movie", ItemID: "tmdb:movie:27205", Watched: true, WatchedAt: watchedAt, ExternalIDs: map[string]string{"tmdb": "27205"}}}
	trending := viewNamed(t, h, tok, "Trending Movies")
	items := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+trending+"&SortBy=DatePlayed&SortOrder=Descending", tok, nil)).Items
	if len(items) != 2 || items[0].Name != "Inception" {
		t.Fatalf("sorted by date played = %v", itemNames(items))
	}
	d := items[0].UserData
	if d == nil || !d.Played || d.PlayCount != 1 || d.LastPlayedDate == nil || !d.LastPlayedDate.Equal(watchedAt) {
		t.Fatalf("user data = %+v", d)
	}
}

type resumingHistory struct {
	*fakeHistory
	rows []models.PlaybackProgress
}

func (h resumingHistory) ListPlaybackProgress(id string) ([]models.PlaybackProgress, error) {
	rows, _ := h.fakeHistory.ListPlaybackProgress(id)
	return append(rows, h.rows...), nil
}

// Home screens ask Next Up without resumable episodes (they are in Continue
// Watching) and only for series active since a cutoff.
func TestNextUpResumableAndCutoff(t *testing.T) {
	h, tok := browseHarness(t)
	next := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/NextUp", tok, nil))
	if next.TotalRecordCount != 1 {
		t.Fatalf("next up = %v", itemNames(next.Items))
	}
	ref, _ := h.srv.ids.get(next.Items[0].ID)
	h.srv.deps.History = resumingHistory{fakeHistory: h.history, rows: []models.PlaybackProgress{{MediaType: "episode", ItemID: ref.Source, Position: 300, Duration: 3000, PercentWatched: 10, UpdatedAt: time.Now()}}}
	h.srv.invalidateUserState(h.alice.ID)

	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/NextUp", tok, nil)); got.TotalRecordCount != 1 || got.Items[0].UserData.PlaybackPositionTicks == 0 {
		t.Fatalf("default keeps the resumable episode: %+v", got.Items)
	}
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/NextUp?enableResumable=false", tok, nil)); got.TotalRecordCount != 0 {
		t.Fatalf("EnableResumable=false = %v", itemNames(got.Items))
	}
	cutoff := url.QueryEscape(time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339))
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/NextUp?NextUpDateCutoff="+cutoff, tok, nil)); got.TotalRecordCount != 0 {
		t.Fatalf("cutoff = %v", itemNames(got.Items))
	}
}

func TestEpisodesSpecialsAdjacentRandomAndNotFound(t *testing.T) {
	h, tok := browseHarness(t)
	series := deriveID(refSeries, "tmdb:tv:1399")
	h.srv.ids.put(refSeries, "tmdb:tv:1399", refContext{Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}})

	all := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes", tok, nil))
	if got := itemNames(all.Items); len(got) != 3 || got[0] != "Pilot" || got[2] != "Making Of" {
		t.Fatalf("episodes = %v", got)
	}
	special := all.Items[2].ID
	// A special played with queueing starts the queue at the special.
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?StartItemId="+special, tok, nil)); len(got.Items) != 1 || got.Items[0].ID != special {
		t.Fatalf("start at special = %v", itemNames(got.Items))
	}
	adjacent := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?AdjacentTo="+all.Items[1].ID, tok, nil))
	if got := itemNames(adjacent.Items); len(got) != 3 || got[0] != "Pilot" || got[1] != "Second" {
		t.Fatalf("adjacent = %v", got)
	}
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?AdjacentTo="+all.Items[0].ID, tok, nil)); len(got.Items) != 2 {
		t.Fatalf("adjacent to the first = %v", itemNames(got.Items))
	}
	// A season still lists only its own episodes.
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?Season=1", tok, nil)); len(got.Items) != 2 {
		t.Fatalf("season 1 = %v", itemNames(got.Items))
	}
	shuffled := false
	for i := 0; i < 30 && !shuffled; i++ {
		got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Episodes?SortBy=Random", tok, nil))
		if len(got.Items) != 3 {
			t.Fatalf("random = %v", itemNames(got.Items))
		}
		shuffled = got.Items[0].Name != "Pilot" || got.Items[1].Name != "Second"
	}
	if !shuffled {
		t.Fatal("SortBy=Random never changed the order")
	}
	seasons := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series+"/Seasons?IsSpecialSeason=false", tok, nil))
	if len(seasons.Items) != 1 || *seasons.Items[0].IndexNumber != 1 {
		t.Fatalf("regular seasons = %v", itemNames(seasons.Items))
	}

	unknown := "0123456789abcdef0123456789abcdef"
	for _, path := range []string{"/Shows/" + unknown + "/Episodes", "/Shows/" + unknown + "/Seasons", "/Shows/" + series + "/Episodes?SeasonId=" + unknown} {
		if rec := h.do(http.MethodGet, path, tok, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
}

func TestStudiosSearchAndItemCounts(t *testing.T) {
	h, tok := browseHarness(t)
	shows := viewNamed(t, h, tok, "Trending Shows")
	all := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Studios?ParentId="+shows, tok, nil))
	if all.TotalRecordCount != 2 {
		t.Fatalf("studios = %v", itemNames(all.Items))
	}
	found := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Studios?ParentId="+shows+"&SearchTerm=net&Fields=ItemCounts", tok, nil))
	if found.TotalRecordCount != 1 || found.Items[0].Name != "Netflix" || found.Items[0].SeriesCount == nil || *found.Items[0].SeriesCount != 1 {
		t.Fatalf("studio search = %+v", found.Items)
	}
	genres := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Genres?ParentId="+shows+"&Fields=ItemCounts", tok, nil))
	if genres.TotalRecordCount != 2 || genres.Items[0].Name != "Drama" || *genres.Items[0].SeriesCount != 2 || *genres.Items[0].MovieCount != 0 {
		t.Fatalf("genre counts = %+v", genres.Items)
	}
}

// jellyfin-web only shows the Movies/Shows sections of a person, genre or
// studio page when the item carries the counts.
func TestDetailCountsForPersonAndGenre(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	h.srv.deps.Watchlist.(*fakeWatchlist).items[0].Genres = []string{"Action"}
	tok := h.login("Living Room", "alice-pass")
	person := h.srv.ids.put(refPerson, "tmdb:person:6384", refContext{Name: "Keanu Reeves"})
	p := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+person, tok, nil))
	if p.MovieCount == nil || *p.MovieCount != 2 || p.SeriesCount == nil || *p.SeriesCount != 0 {
		t.Fatalf("person counts = %v %v", p.MovieCount, p.SeriesCount)
	}
	genre := h.srv.genreID("Action")
	g := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+genre, tok, nil))
	if g.MovieCount == nil || *g.MovieCount != 1 {
		t.Fatalf("genre counts = %v", g.MovieCount)
	}
}

// Playing a collection asks for its non-folder items recursively; a series
// in it stands for its episodes.
func TestPlayingListExpandsSeries(t *testing.T) {
	h, lists := listHarness(t)
	tok := h.login("Living Room", "alice-pass")
	list, err := lists.CreateList(h.alice.ID, "Mix")
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []models.WatchlistUpsert{
		{ID: "tmdb:movie:603", MediaType: "movie", Name: "The Matrix", ExternalIDs: map[string]string{"tmdb": "603"}},
		{ID: "tmdb:tv:1399", MediaType: "series", Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}},
	} {
		if _, err := lists.AddItem(h.alice.ID, list.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	id := h.srv.listItemID(&principal{Profile: h.alice}, list)
	plain := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+id, tok, nil))
	if plain.TotalRecordCount != 2 {
		t.Fatalf("list = %v", itemNames(plain.Items))
	}
	play := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+id+"&Recursive=true&Filters=IsNotFolder&MediaTypes=Audio,Video", tok, nil))
	got := map[string]bool{}
	for _, item := range play.Items {
		got[item.Name] = item.Type != dto.KindSeries
	}
	if len(play.Items) != 3 || !got["The Matrix"] || !got["Pilot"] || !got["Second"] {
		t.Fatalf("play queue = %v", itemNames(play.Items))
	}
	// Android TV plays a collection by item types.
	atv := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+id+"&Recursive=true&IsMissing=false&IncludeItemTypes=Episode,Movie,Video", tok, nil))
	if atv.TotalRecordCount != 3 {
		t.Fatalf("android tv queue = %v", itemNames(atv.Items))
	}
	if browse := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+id+"&Recursive=true&IncludeItemTypes=Movie,Series", tok, nil)); browse.TotalRecordCount != 2 {
		t.Fatalf("browsing = %v", itemNames(browse.Items))
	}
}

// jellyfin-web's backdrops ask MaxOfficialRating; ratings compare by age.
func TestOfficialRatingRange(t *testing.T) {
	h, tok := browseHarness(t)
	trending := viewNamed(t, h, tok, "Trending Movies")
	get := func(query string) []string {
		t.Helper()
		return itemNames(decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Items?ParentId="+trending+"&"+query, tok, nil)).Items)
	}
	if got := get("MaxOfficialRating=PG-13"); len(got) != 1 || got[0] != "Inception" {
		t.Fatalf("max PG-13 = %v", got)
	}
	if got := get("MinOfficialRating=TV-14"); len(got) != 1 || got[0] != "The Matrix" {
		t.Fatalf("min TV-14 = %v", got)
	}
	if got := get("MaxOfficialRating=Unknown"); len(got) != 2 {
		t.Fatalf("unknown max = %v", got)
	}
	if age := ratingAgeOf("tv-ma"); age == nil || *age != 17 || ratingAgeOf("") != nil {
		t.Fatal("rating ages")
	}
}

// jellyfin-web's backdrops sort IsFavoriteOrLiked,Random: favourites first,
// each group shuffled.
func TestSortRandomAfterKeys(t *testing.T) {
	fav := &dto.UserItemData{IsFavorite: true}
	orders := map[string]bool{}
	for range 40 {
		items := []dto.BaseItemDto{{Name: "a"}, {Name: "F1", UserData: fav}, {Name: "b"}, {Name: "c"}, {Name: "F2", UserData: fav}}
		sortItems(items, []string{"IsFavoriteOrLiked", "Random"}, "Descending")
		if items[0].UserData == nil || items[1].UserData == nil {
			t.Fatalf("favourites not first: %v", itemNames(items))
		}
		orders[strings.Join(itemNames(items[2:]), "")] = true
	}
	if len(orders) < 2 {
		t.Fatalf("rest never shuffled: %v", orders)
	}
}
