package jellyfinbridge

import (
	"net/http"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// A catalog series is listed with a placeholder season count until its
// details were read; then with the seasons that have aired episodes.
func TestSeriesListedWithItsSeasonCount(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	series := h.srv.seriesRefFrom(titleInfo{MediaType: "series", ID: "tvdb:series:1", Name: "Show", ExternalIDs: map[string]string{"tvdb": "1"}})
	if n := deref(h.srv.titleItem(nil, series.Info).ChildCount); n != 1 {
		t.Fatalf("placeholder = %d", n)
	}
	aired := []models.SeriesEpisode{{SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2020-01-01"}}
	h.srv.noteSeasons(series, &models.SeriesDetails{Seasons: []models.SeriesSeason{
		{Number: 0, Episodes: aired}, {Number: 1, Episodes: aired}, {Number: 2, Episodes: aired}, {Number: 3},
	}})
	if n := deref(h.srv.titleItem(nil, series.Info).ChildCount); n != 3 {
		t.Fatalf("listed with %d seasons", n)
	}
	// Another ordering numbers other seasons: it does not count.
	h.srv.noteSeasons(seriesRef{GUID: series.GUID, Ordering: "dvd"}, &models.SeriesDetails{Seasons: []models.SeriesSeason{{Number: 1, Episodes: aired}}})
	if n := deref(h.srv.titleItem(nil, series.Info).ChildCount); n != 3 {
		t.Fatalf("after another ordering: %d seasons", n)
	}
	// Details without an aired season any more drop the count.
	h.srv.noteSeasons(series, &models.SeriesDetails{Seasons: []models.SeriesSeason{{Number: 1}}})
	if n := deref(h.srv.titleItem(nil, series.Info).ChildCount); n != 1 {
		t.Fatalf("listed with %d seasons, want the placeholder again", n)
	}
}

// Opening the seasons of a series reads its details, so lists know its
// seasons from then on. The series page alone asks the metadata services for
// nothing more.
func TestSeriesSeasonsNoteTheCount(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	series := h.srv.seriesRefFrom(titleInfo{MediaType: "series", ID: "tvdb:series:7", Name: "Seven", ExternalIDs: map[string]string{"tvdb": "7"}})
	decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+series.GUID, tok, nil))
	if _, ok := h.srv.seasons.Load(series.GUID); ok {
		t.Fatal("the series page counted the seasons")
	}
	decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/Shows/"+series.GUID+"/Seasons", tok, nil))
	if n, ok := h.srv.seasons.Load(series.GUID); !ok || n.(seasonTally).all != 1 || n.(seasonTally).numbered != 1 {
		t.Fatalf("seasons = %v/%v", n, ok)
	}
	if n := deref(h.srv.titleItem(nil, series.Info).ChildCount); n != 1 {
		t.Fatalf("listed with %d seasons", n)
	}
}

// The counts start over beyond maxSeasonTallies.
func TestSeasonCountIsBounded(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	aired := &models.SeriesDetails{Seasons: []models.SeriesSeason{{Number: 1, Episodes: []models.SeriesEpisode{{SeasonNumber: 1, EpisodeNumber: 1, AiredDate: "2020-01-01"}}}}}
	h.srv.noteSeasons(seriesRef{GUID: "first"}, aired)
	h.srv.seasonCount.Store(maxSeasonTallies)
	h.srv.noteSeasons(seriesRef{GUID: "second"}, aired)
	if _, ok := h.srv.seasons.Load("first"); ok {
		t.Fatal("want the counts cleared beyond maxSeasonTallies")
	}
	h.srv.noteSeasons(seriesRef{GUID: "third"}, aired)
	if _, ok := h.srv.seasons.Load("third"); !ok {
		t.Fatal("want counting to go on after the clear")
	}
}
