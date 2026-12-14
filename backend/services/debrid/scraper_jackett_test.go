package debrid

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestJackettExtractInfoHash(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "valid magnet with 40-char hex hash",
			input:    "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=test",
			expected: "0123456789abcdef0123456789abcdef01234567",
		},
		{
			name:     "valid magnet with uppercase hash",
			input:    "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=test",
			expected: "abcdef0123456789abcdef0123456789abcdef01",
		},
		{
			name:     "valid magnet with 32-char base32 hash",
			input:    "magnet:?xt=urn:btih:MFZWIZLOMVZHI3TUEB2XAYLOMRSXE2LF&dn=test",
			expected: "mfzwizlomvzhi3tueb2xaylomrsxe2lf",
		},
		{
			name:     "not a magnet link",
			input:    "https://example.com/download/123",
			expected: "",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "magnet without infohash",
			input:    "magnet:?dn=test",
			expected: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := jackettExtractInfoHash(tc.input)
			if result != tc.expected {
				t.Errorf("jackettExtractInfoHash(%q) = %q, want %q", tc.input, result, tc.expected)
			}
		})
	}
}

func TestExtractResolution(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"4K", "Movie.Name.2024.2160p.UHD.BluRay.x265", "4K"},
		{"4k lowercase", "movie.name.4k.hdr.x265", "4K"},
		{"UHD", "Movie.Name.2024.UHD.BluRay", "4K"},
		{"1080p", "Movie.Name.2024.1080p.BluRay.x264", "1080p"},
		{"1080i", "Movie.Name.2024.1080i.HDTV", "1080p"},
		{"720p", "Movie.Name.2024.720p.WEB-DL", "720p"},
		{"480p", "Movie.Name.2024.480p.HDTV", "480p"},
		{"SD", "Movie.Name.2024.SD.HDTV", "480p"},
		{"no resolution", "Movie.Name.2024.WEB-DL", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := extractResolution(tc.input)
			if result != tc.expected {
				t.Errorf("extractResolution(%q) = %q, want %q", tc.input, result, tc.expected)
			}
		})
	}
}

func TestBuildMagnetFromHash(t *testing.T) {
	hash := "abcdef1234567890abcdef1234567890abcdef12"
	title := "Test Movie 2024"

	magnet := buildMagnetFromHash(hash, title)

	if magnet == "" {
		t.Error("expected non-empty magnet link")
	}
	if magnet != "magnet:?xt=urn:btih:abcdef1234567890abcdef1234567890abcdef12&dn=Test+Movie+2024" {
		t.Errorf("unexpected magnet format: %s", magnet)
	}
}

func TestJackettScraperName(t *testing.T) {
	scraper := NewJackettScraper("http://localhost:9117", "testkey", "Jackett", nil)
	if scraper.Name() != "Jackett" {
		t.Errorf("expected scraper name 'Jackett', got %q", scraper.Name())
	}
}

func TestJackettParseResponse(t *testing.T) {
	xmlResponse := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>Jackett</title>
    <item>
      <title>Test.Movie.2024.1080p.BluRay.x264-GROUP</title>
      <guid>magnet:?xt=urn:btih:a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2&amp;dn=Test</guid>
      <link>magnet:?xt=urn:btih:a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2&amp;dn=Test</link>
      <size>4000000000</size>
      <pubDate>Sun, 01 Dec 2024 12:00:00 +0000</pubDate>
      <torznab:attr name="seeders" value="150"/>
      <torznab:attr name="peers" value="200"/>
      <torznab:attr name="infohash" value="a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"/>
      <torznab:attr name="tracker" value="TestTracker"/>
    </item>
    <item>
      <title>Another.Movie.2024.720p.WEB-DL</title>
      <guid>https://tracker.com/download/123</guid>
      <link>https://tracker.com/download/123</link>
      <size>2000000000</size>
      <torznab:attr name="seeders" value="50"/>
      <torznab:attr name="infohash" value="b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"/>
    </item>
    <item>
      <title>No.Hash.Movie.2024</title>
      <guid>https://tracker.com/download/456</guid>
      <link>https://tracker.com/download/456</link>
      <size>1000000000</size>
    </item>
  </channel>
</rss>`

	scraper := NewJackettScraper("http://localhost:9117", "testkey", "Jackett", nil)
	results, err := scraper.parseResponse([]byte(xmlResponse))
	if err != nil {
		t.Fatalf("parseResponse failed: %v", err)
	}

	// Should have 3 results:
	// - 2 with infohash
	// - 1 without infohash but with torrent URL (now supported)
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}

	// Check first result (has infohash and magnet)
	first := results[0]
	if first.Title != "Test.Movie.2024.1080p.BluRay.x264-GROUP" {
		t.Errorf("unexpected title: %s", first.Title)
	}
	if first.InfoHash != "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2" {
		t.Errorf("unexpected infohash: %s", first.InfoHash)
	}
	if first.SizeBytes != 4000000000 {
		t.Errorf("unexpected size: %d", first.SizeBytes)
	}
	if first.Seeders != 150 {
		t.Errorf("unexpected seeders: %d", first.Seeders)
	}
	if first.PublishDate.IsZero() {
		t.Fatal("expected Jackett pubDate to be preserved")
	}
	if first.Resolution != "1080p" {
		t.Errorf("unexpected resolution: %s", first.Resolution)
	}
	if first.Provider != "TestTracker" {
		t.Errorf("unexpected provider: %s", first.Provider)
	}

	// Check second result (has infohash from attribute)
	second := results[1]
	if second.InfoHash != "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3" {
		t.Errorf("unexpected infohash: %s", second.InfoHash)
	}
	if second.Resolution != "720p" {
		t.Errorf("unexpected resolution: %s", second.Resolution)
	}

	// Check third result (no infohash, but has torrent URL)
	third := results[2]
	if third.Title != "No.Hash.Movie.2024" {
		t.Errorf("unexpected title: %s", third.Title)
	}
	if third.InfoHash != "" {
		t.Errorf("expected empty infohash, got: %s", third.InfoHash)
	}
	if third.TorrentURL != "https://tracker.com/download/456" {
		t.Errorf("expected torrent URL, got: %s", third.TorrentURL)
	}
	if third.Magnet != "" {
		t.Errorf("expected empty magnet, got: %s", third.Magnet)
	}
}

func TestJackettSearchMovie(t *testing.T) {
	// Create a test server that returns mock Jackett response
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify query parameters
		query := r.URL.Query()
		if query.Get("t") != "movie" {
			t.Errorf("expected t=movie, got t=%s", query.Get("t"))
		}
		if query.Get("q") != "The Matrix 1999" {
			t.Errorf("expected q='The Matrix 1999', got q=%s", query.Get("q"))
		}
		if query.Get("apikey") != "testkey" {
			t.Errorf("expected apikey=testkey, got apikey=%s", query.Get("apikey"))
		}

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>The.Matrix.1999.1080p.BluRay</title>
      <guid>magnet:?xt=urn:btih:1234567890abcdef1234567890abcdef12345678</guid>
      <size>5000000000</size>
      <torznab:attr name="infohash" value="1234567890abcdef1234567890abcdef12345678"/>
      <torznab:attr name="seeders" value="200"/>
    </item>
  </channel>
</rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	results, err := scraper.searchMovie(context.Background(), "The Matrix", 1999)
	if err != nil {
		t.Fatalf("searchMovie failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}

	if results[0].Title != "The.Matrix.1999.1080p.BluRay" {
		t.Errorf("unexpected title: %s", results[0].Title)
	}
}

func TestProwlarrSearchUsesProvidedTorznabEndpoint(t *testing.T) {
	var gotPath string
	var gotAPIKey string
	var gotType string
	var gotQuery string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAPIKey = r.URL.Query().Get("apikey")
		gotType = r.URL.Query().Get("t")
		gotQuery = r.URL.Query().Get("q")

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <item>
      <title>The.Matrix.1999.1080p.BluRay</title>
      <guid>magnet:?xt=urn:btih:1234567890abcdef1234567890abcdef12345678</guid>
      <size>1000000000</size>
      <torznab:attr name="infohash" value="1234567890abcdef1234567890abcdef12345678"/>
    </item>
  </channel>
</rss>`))
	}))
	defer server.Close()

	endpoint := server.URL + "/7"
	scraper := NewProwlarrScraper(endpoint, "prowlarr-key", "Prowlarr Test", server.Client())
	results, err := scraper.Search(context.Background(), SearchRequest{
		Query: "The Matrix 1999",
		Parsed: ParsedQuery{
			Title:     "The Matrix",
			Year:      1999,
			MediaType: MediaTypeMovie,
		},
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if gotPath != "/7/api" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAPIKey != "prowlarr-key" {
		t.Fatalf("apikey = %q", gotAPIKey)
	}
	if gotType != "movie" {
		t.Fatalf("t = %q", gotType)
	}
	if gotQuery != "The Matrix 1999" {
		t.Fatalf("q = %q", gotQuery)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Indexer != "Prowlarr Test" {
		t.Fatalf("indexer = %q", results[0].Indexer)
	}
	if results[0].Source != "Prowlarr Test" {
		t.Fatalf("source = %q", results[0].Source)
	}
}

func TestJackettSearchUFCMovieUsesGenericEventQuery(t *testing.T) {
	var requests []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		requests = append(requests, query.Get("t")+"|"+query.Get("q"))

		if query.Get("t") != "search" || query.Get("q") != "UFC 322" {
			w.WriteHeader(http.StatusInternalServerError)
			t.Fatalf("unexpected request t=%q q=%q", query.Get("t"), query.Get("q"))
		}

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>UFC.322.Della.Maddalena.vs.Makhachev.PPV.1080p.WEB.h264-VERUM</title>
      <guid>magnet:?xt=urn:btih:2222222222222222222222222222222222222222</guid>
      <size>8000000000</size>
      <torznab:attr name="infohash" value="2222222222222222222222222222222222222222"/>
      <torznab:attr name="seeders" value="77"/>
    </item>
  </channel>
</rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	results, err := scraper.Search(context.Background(), SearchRequest{
		Query: "UFC 322: Della Maddalena vs Makhachev 2025",
		Parsed: ParsedQuery{
			Title:     "UFC 322: Della Maddalena vs Makhachev",
			Year:      2025,
			MediaType: MediaTypeMovie,
		},
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if len(requests) != 1 {
		t.Fatalf("expected only generic event search, got %v", requests)
	}
	if requests[0] != "search|UFC 322" {
		t.Fatalf("request = %q", requests[0])
	}
}

func TestJackettSearchUFCMovieFallsBackToMovieWhenGenericEmpty(t *testing.T) {
	var requests []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		requests = append(requests, query.Get("t")+"|"+query.Get("q"))

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		if query.Get("t") == "search" {
			w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel></channel></rss>`))
			return
		}
		if query.Get("t") != "movie" {
			t.Fatalf("unexpected request t=%q q=%q", query.Get("t"), query.Get("q"))
		}
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>UFC.322.Movie.Fallback.1080p</title>
      <guid>magnet:?xt=urn:btih:3333333333333333333333333333333333333333</guid>
      <size>8000000000</size>
      <torznab:attr name="infohash" value="3333333333333333333333333333333333333333"/>
    </item>
  </channel>
</rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	results, err := scraper.Search(context.Background(), SearchRequest{
		Query: "UFC 322: Della Maddalena vs Makhachev 2025",
		Parsed: ParsedQuery{
			Title:     "UFC 322: Della Maddalena vs Makhachev",
			Year:      2025,
			MediaType: MediaTypeMovie,
		},
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	expected := []string{
		"search|UFC 322",
		"movie|UFC 322: Della Maddalena vs Makhachev 2025",
	}
	if len(requests) != len(expected) {
		t.Fatalf("requests = %v, want %v", requests, expected)
	}
	for i := range expected {
		if requests[i] != expected[i] {
			t.Fatalf("requests = %v, want %v", requests, expected)
		}
	}
}

func TestSportsEventSearchQuery(t *testing.T) {
	tests := []struct {
		title string
		want  string
	}{
		{title: "UFC 322: Della Maddalena vs Makhachev", want: "UFC 322"},
		{title: "UFC 322 Della Maddalena vs Makhachev", want: "UFC 322"},
		{title: "ufc 322: Della Maddalena vs Makhachev", want: "UFC 322"},
		{title: "UFC Fight Night", want: ""},
		{title: "The Matrix", want: ""},
	}

	for _, tc := range tests {
		if got := SportsEventSearchQuery(tc.title); got != tc.want {
			t.Fatalf("SportsEventSearchQuery(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

func TestJackettSearchTV(t *testing.T) {
	// Create a test server that returns mock Jackett response
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify query parameters
		query := r.URL.Query()
		if query.Get("t") != "tvsearch" {
			t.Errorf("expected t=tvsearch, got t=%s", query.Get("t"))
		}
		if query.Get("q") != "Breaking Bad" {
			t.Errorf("expected q='Breaking Bad', got q=%s", query.Get("q"))
		}
		if query.Get("season") != "5" {
			t.Errorf("expected season=5, got season=%s", query.Get("season"))
		}
		if query.Get("ep") != "16" {
			t.Errorf("expected ep=16, got ep=%s", query.Get("ep"))
		}

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Breaking.Bad.S05E16.1080p.BluRay</title>
      <guid>magnet:?xt=urn:btih:abcdef1234567890abcdef1234567890abcdef12</guid>
      <size>3000000000</size>
      <torznab:attr name="infohash" value="abcdef1234567890abcdef1234567890abcdef12"/>
      <torznab:attr name="seeders" value="100"/>
    </item>
  </channel>
</rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	results, err := scraper.searchTV(context.Background(), "Breaking Bad", 5, 16)
	if err != nil {
		t.Fatalf("searchTV failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}

	if results[0].Title != "Breaking.Bad.S05E16.1080p.BluRay" {
		t.Errorf("unexpected title: %s", results[0].Title)
	}
}

func TestJackettSearchDailyTVIncludesHumanDateFormats(t *testing.T) {
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("t") != "search" {
			t.Errorf("request type = %q, want search", query.Get("t"))
		}
		queries = append(queries, query.Get("q"))
		w.Header().Set("Content-Type", "application/xml")
		switch query.Get("q") {
		case "Coronation Street 24th Aug 2026":
			_, _ = w.Write([]byte(`<rss><channel><item><title>Coronation Street 24th Aug 2026 1080p</title><guid>ordinal-date</guid></item></channel></rss>`))
		case "Coronation Street 24 Aug 2026":
			_, _ = w.Write([]byte(`<rss><channel><item><title>Coronation Street 24 Aug 2026 720p</title><guid>human-date</guid></item></channel></rss>`))
		default:
			_, _ = w.Write([]byte(`<rss><channel></channel></rss>`))
		}
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", server.Client())
	results, err := scraper.searchDailyTV(t.Context(), "Coronation Street", "2026-08-24")
	if err != nil {
		t.Fatalf("searchDailyTV: %v", err)
	}
	wantQueries := []string{
		"Coronation Street 2026.08.24",
		"Coronation Street 24th Aug 2026",
		"Coronation Street 24 Aug 2026",
	}
	if len(queries) != len(wantQueries) {
		t.Fatalf("queries = %v, want %v", queries, wantQueries)
	}
	for i := range wantQueries {
		if queries[i] != wantQueries[i] {
			t.Fatalf("query[%d] = %q, want %q", i, queries[i], wantQueries[i])
		}
	}
	if len(results) != 2 {
		t.Fatalf("merged results = %d, want 2", len(results))
	}
}

func TestJackettSearchReleasedEpisodeFallsBackToSeason(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		query := r.URL.Query()
		if query.Get("t") != "tvsearch" || query.Get("q") != "Captain Star" || query.Get("season") != "1" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/xml")
		if requests == 1 {
			if query.Get("ep") != "1" {
				t.Errorf("exact request ep = %q, want 1", query.Get("ep"))
			}
			_, _ = w.Write([]byte(`<rss><channel></channel></rss>`))
			return
		}
		if query.Get("ep") != "" {
			t.Errorf("season fallback ep = %q, want empty", query.Get("ep"))
		}
		_, _ = w.Write([]byte(`<rss><channel><item><title>Captain Star (1997-1998) S01-S02 Complete 480p WEB x264</title><guid>magnet:?xt=urn:btih:abcdef1234567890abcdef1234567890abcdef12</guid></item></channel></rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	results, err := scraper.Search(context.Background(), SearchRequest{
		Query:           "Captain Star S01E01",
		EpisodeReleased: true,
		Parsed: ParsedQuery{
			Title: "Captain Star", Season: 1, Episode: 1, MediaType: MediaTypeSeries,
		},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if len(results) != 1 || !strings.Contains(results[0].Title, "S01-S02 Complete") {
		t.Fatalf("results = %+v, want complete-series fallback", results)
	}
}

func TestJackettSearchUnreleasedEpisodeDoesNotFallback(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<rss><channel></channel></rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	results, err := scraper.Search(context.Background(), SearchRequest{
		Query: "Future Show S01E01",
		Parsed: ParsedQuery{
			Title: "Future Show", Season: 1, Episode: 1, MediaType: MediaTypeSeries,
		},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 0 || requests != 1 {
		t.Fatalf("results = %d, requests = %d; want 0, 1", len(results), requests)
	}
}

func TestJackettSearchExactResultDoesNotFallback(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<rss><channel><item><title>Captain Star S01E01</title><guid>magnet:?xt=urn:btih:abcdef1234567890abcdef1234567890abcdef12</guid></item></channel></rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	results, err := scraper.Search(context.Background(), SearchRequest{
		Query:           "Captain Star S01E01",
		EpisodeReleased: true,
		Parsed: ParsedQuery{
			Title: "Captain Star", Season: 1, Episode: 1, MediaType: MediaTypeSeries,
		},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 || requests != 1 {
		t.Fatalf("results = %d, requests = %d; want 1, 1", len(results), requests)
	}
}

func TestJackettSearch(t *testing.T) {
	// Create a test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Test.Movie.2024.1080p</title>
      <guid>magnet:?xt=urn:btih:1111111111111111111111111111111111111111</guid>
      <size>4000000000</size>
      <torznab:attr name="infohash" value="1111111111111111111111111111111111111111"/>
      <torznab:attr name="seeders" value="50"/>
    </item>
  </channel>
</rss>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)

	// Test movie search
	req := SearchRequest{
		Query:      "Test Movie 2024",
		MaxResults: 10,
		Parsed: ParsedQuery{
			Title:     "Test Movie",
			Year:      2024,
			MediaType: MediaTypeMovie,
		},
	}

	results, err := scraper.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}

	if len(results) == 0 {
		t.Fatal("expected at least 1 result")
	}
}

func TestJackettTestConnection(t *testing.T) {
	// Create a test server that simulates capabilities response
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("t") != "caps" {
			t.Errorf("expected t=caps, got t=%s", query.Get("t"))
		}

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server title="Jackett" />
  <searching>
    <search available="yes" />
    <tv-search available="yes" />
    <movie-search available="yes" />
  </searching>
</caps>`))
	}))
	defer server.Close()

	scraper := NewJackettScraper(server.URL, "testkey", "Jackett", nil)
	err := scraper.TestConnection(context.Background())
	if err != nil {
		t.Fatalf("TestConnection failed: %v", err)
	}
}

func TestJackettDeduplication(t *testing.T) {
	// XML with duplicate infohash
	xmlResponse := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Same.Movie.Different.Title</title>
      <guid>magnet:?xt=urn:btih:samehash1234567890abcdef1234567890abcd</guid>
      <size>4000000000</size>
      <torznab:attr name="infohash" value="samehash1234567890abcdef1234567890abcd"/>
    </item>
    <item>
      <title>Same.Movie.Another.Source</title>
      <guid>magnet:?xt=urn:btih:samehash1234567890abcdef1234567890abcd</guid>
      <size>4000000000</size>
      <torznab:attr name="infohash" value="samehash1234567890abcdef1234567890abcd"/>
    </item>
  </channel>
</rss>`

	scraper := NewJackettScraper("http://localhost:9117", "testkey", "Jackett", nil)
	results, err := scraper.parseResponse([]byte(xmlResponse))
	if err != nil {
		t.Fatalf("parseResponse failed: %v", err)
	}

	// Should only have 1 result due to deduplication
	if len(results) != 1 {
		t.Errorf("expected 1 deduplicated result, got %d", len(results))
	}
}
