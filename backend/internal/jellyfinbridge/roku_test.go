package jellyfinbridge

import (
	"net/http"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
)

// The requests in this file are those of Jellyfin for Roku 3.2.5.

// Its SDK asks for "/items/", with a slash at the end that ASP.NET ignores.
func TestTrailingSlash(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{BaseURL: "jellyfin"})
	tok := h.login("Living Room", "alice-pass")

	favourites := "?userid=x&Filters=IsFavorite&IsFavorite=true&Limit=26&recursive=true&sortby=SortName&sortOrder=Ascending&EnableTotalRecordCount=false&IncludeItemTypes=Movie"
	for _, path := range []string{"/items", "/items/", "/Items/", "/items//", "/jellyfin/items/"} {
		rec := h.do(http.MethodGet, path+favourites, tok, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		if got := decode[dto.QueryResult[dto.BaseItemDto]](t, rec); guideNames(got.Items) != "The Matrix" {
			t.Fatalf("%s: favourites = %q", path, guideNames(got.Items))
		}
	}

	movie := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/items/"+favourites, tok, nil)).Items[0]
	if rec := h.do(http.MethodGet, "/items/"+movie.ID+"/", tok, nil); rec.Code != http.StatusOK || decode[dto.BaseItemDto](t, rec).ID != movie.ID {
		t.Fatalf("item with a slash at the end: %d", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/Users/AuthenticateByName/", "", map[string]string{"Username": "Living Room", "Pw": "alice-pass"}); rec.Code != http.StatusOK {
		t.Fatalf("sign-in with a slash at the end: %d", rec.Code)
	}
	// Still signed in only, and still a 404 for what does not exist.
	if rec := h.do(http.MethodGet, "/items/", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("/items/ without a token: %d", rec.Code)
	}
	if rec := h.do(http.MethodGet, "/nothing/", tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path: %d", rec.Code)
	}
}

// The guide, favourite channels and channel search ask /items/ for channels.
func TestItemsOfTypeChannel(t *testing.T) {
	h, tok, _ := favoritesHarness(t)
	channels := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels", tok, nil))
	bravo := channels.Items[2].ID
	if rec := h.do(http.MethodPost, "/UserFavoriteItems/"+bravo, tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("favourite: %d", rec.Code)
	}

	movies := ""
	for _, view := range decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/UserViews", tok, nil)).Items {
		if view.CollectionType == dto.CollectionMovies {
			movies = view.ID
		}
	}
	if movies == "" {
		t.Fatal("no movie library")
	}

	guide := "/items/?includeItemTypes=LiveTvChannel&SortBy=SortName&UserId=x&EnableUserData=true&AddCurrentProgram=false&recursive=true"
	for _, tc := range []struct{ name, query, want string }{
		// SortName is the lineup's order, as for /LiveTv/Channels.
		{"guide", guide + "&SortOrder=Ascending", "Charlie,Alpha,Bravo"},
		{"guide, descending", guide + "&SortOrder=Descending", "Bravo,Alpha,Charlie"},
		// The app always sends EnableFavoriteSorting, which /Items does not have.
		{"guide, favourites in place", guide + "&SortOrder=Ascending&EnableFavoriteSorting=true", "Charlie,Alpha,Bravo"},
		{"guide, favourites only", guide + "&SortOrder=Ascending&isFavorite=true", "Bravo"},
		{"guide, search", guide + "&SortOrder=Ascending&searchTerm=AL", "Alpha"},
		{"guide, search in favourites", guide + "&SortOrder=Ascending&searchTerm=AL&isFavorite=true", ""},
		{"guide, page", guide + "&SortOrder=Ascending&StartIndex=1&Limit=1", "Alpha"},
		{"favourites on the home screen", "/items/?Filters=IsFavorite&IsFavorite=true&Limit=26&recursive=true&sortby=SortName&sortOrder=Ascending&IncludeItemTypes=TvChannel", "Bravo"},
		{"favourites by filter alone", "/items/?Filters=IsFavorite&IncludeItemTypes=TvChannel", "Bravo"},
		{"by name", "/items/?IncludeItemTypes=TvChannel&SortBy=Name", "Alpha,Bravo,Charlie"},
		{"a filter no channel passes", "/items/?IncludeItemTypes=TvChannel&Years=1999", ""},
		{"a filter the bridge cannot check", "/items/?IncludeItemTypes=TvChannel&minWidth=5", ""},
		{"another library's channels", "/items/?IncludeItemTypes=TvChannel&Recursive=true&ParentId=" + movies, ""},
		{"channel grid", "/items/?IncludeItemTypes=TvChannel&parentid=&StudioIds=&genreIds=&StartIndex=1&Limit=60", "Alpha,Bravo"},
		{"global search", "/items/?searchTerm=brav&Recursive=true&limit=100&IncludeItemTypes=LiveTvChannel,BoxSet,Video,Audio,Playlist", "Bravo"},
	} {
		rec := h.do(http.MethodGet, tc.query, tok, nil)
		got := decode[dto.QueryResult[dto.BaseItemDto]](t, rec)
		if rec.Code != http.StatusOK || guideNames(got.Items) != tc.want {
			t.Errorf("%s = %d %q, want %q", tc.name, rec.Code, guideNames(got.Items), tc.want)
		}
	}

	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, guide+"&Limit=1&SortOrder=Descending", tok, nil))
	if got.TotalRecordCount != 3 || !got.Items[0].UserData.IsFavorite || got.Items[0].CurrentProgram != nil {
		t.Fatalf("guide page = %d channels, %+v", got.TotalRecordCount, got.Items[0])
	}
	// The programme on air comes with the page, unless turned off as above.
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/items/?IncludeItemTypes=TvChannel&StartIndex=1&Limit=1", tok, nil))
	if got.TotalRecordCount != 3 || len(got.Items) != 1 || got.Items[0].CurrentProgram == nil || got.Items[0].CurrentProgram.Name != "Two now" || got.Items[0].ChannelNumber != "2" {
		t.Fatalf("channel with its programme = %d channels, %+v", got.TotalRecordCount, got.Items)
	}
	// Channels found by a search over several types show their heart too.
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/items/?searchTerm=brav&IncludeItemTypes=LiveTvChannel,BoxSet", tok, nil))
	if len(got.Items) != 1 || !got.Items[0].UserData.IsFavorite {
		t.Fatalf("searched channel = %+v", got.Items)
	}
	// "Play a random channel".
	random := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/items/?includeItemTypes=TVChannel&sortBy=Random&Recursive=true", tok, nil))
	if len(random.Items) != 3 {
		t.Fatalf("random channels = %s", guideNames(random.Items))
	}
}

func TestAdditionalPartsAreEmpty(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	rec := h.do(http.MethodGet, "/videos/"+deriveID(refMovie, "tmdb:movie:603")+"/additionalparts", tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, rec); got.Items == nil || got.TotalRecordCount != 0 {
		t.Fatalf("parts = %+v", got)
	}
}
