package indexer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"novastream/config"
	"novastream/internal/providerbreaker"
	"novastream/models"
	"novastream/services/debrid"
)

// Hell's Kitchen (US) is a TVDB "Game Show" (classified daily) but releases use
// S##E##. When every date query is empty, the season/episode queries must run.
func TestDailySearchFallsBackToSeasonEpisodeWhenDatesMiss(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		calls = append(calls, q.Get("t")+"|"+q.Get("q")+"|"+q.Get("tvdbid")+"|"+q.Get("season")+"|"+q.Get("ep"))
		w.Header().Set("Content-Type", "application/xml")
		if q.Get("tvdbid") == "74897" && q.Get("season") == "25" && q.Get("ep") == "1" {
			fmt.Fprint(w, `<rss><channel><item><title>Hells.Kitchen.US.S25E01.1080p.WEB.h264</title><guid>a</guid></item></channel></rss>`)
			return
		}
		fmt.Fprint(w, `<rss><channel></channel></rss>`)
	}))
	defer server.Close()
	svc := &Service{httpc: server.Client(), providerBreaker: providerbreaker.New()}
	settings := config.Settings{
		Indexers:  []config.IndexerConfig{{Name: "Fixture", URL: server.URL, Type: "newznab", Enabled: true}},
		Streaming: config.StreamingSettings{MaxDailyUsenetQueries: 2},
	}
	opts := SearchOptions{Query: "Hell's Kitchen (US) S25E01", MediaType: "series", IsDaily: true, TargetAirDate: "2026-09-24", TVDBID: 74897, SkipFilter: true}
	results, err := svc.searchDailyUsenet(t.Context(), settings, opts, debrid.ParseQuery(opts.Query), nil, nil, models.FilterSettings{}, true)
	if err != nil || len(results) != 1 {
		t.Fatalf("want 1 S25E01 result, got %v, %v (calls %v)", results, err, calls)
	}
	if len(calls) != 3 {
		t.Fatalf("want 2 date attempts + 1 season/episode fallback, got %v", calls)
	}
}

func TestDailySeasonEpisodeFallbacksSkippedWhenDateMatches(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<rss><channel><item><title>Show.2026.09.24.1080p.WEB</title><guid>a</guid></item></channel></rss>`)
	}))
	defer server.Close()
	svc := &Service{httpc: server.Client(), providerBreaker: providerbreaker.New()}
	settings := config.Settings{
		Indexers:  []config.IndexerConfig{{Name: "Fixture", URL: server.URL, Type: "newznab", Enabled: true}},
		Streaming: config.StreamingSettings{MaxDailyUsenetQueries: 5},
	}
	opts := SearchOptions{Query: "Show S2026E100", MediaType: "series", IsDaily: true, TargetAirDate: "2026-09-24", TVDBID: 1, SkipFilter: true}
	if _, err := svc.searchDailyUsenet(t.Context(), settings, opts, debrid.ParseQuery(opts.Query), nil, nil, models.FilterSettings{}, true); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("date match should stop the tier, got %d calls", calls)
	}
}
