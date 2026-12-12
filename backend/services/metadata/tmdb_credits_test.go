package metadata

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"novastream/models"
)

func tmdbCastPayload(n int) string {
	parts := make([]string, n)
	for i := range n {
		parts[i] = fmt.Sprintf(`{"id":%d,"name":"Actor %d","character":"Role %d","order":%d}`, i+1, i, i, i)
	}
	return `{"cast":[` + strings.Join(parts, ",") + `]}`
}

func TestFetchMovieCreditsKeepsTopBilledCastUpToLimit(t *testing.T) {
	tmdbHTTP := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(tmdbCastPayload(45))), Header: make(http.Header)}, nil
	})}
	client := newTMDBClient("tmdb-key", "en", tmdbHTTP, newFileCache(t.TempDir(), 24))
	credits, err := client.fetchMovieCredits(context.Background(), 7)
	if err != nil {
		t.Fatalf("fetchMovieCredits: %v", err)
	}
	if len(credits.Cast) != tmdbCastLimit {
		t.Fatalf("cast = %d, want %d", len(credits.Cast), tmdbCastLimit)
	}
	if credits.Cast[0].Name != "Actor 0" || credits.Cast[tmdbCastLimit-1].Order != tmdbCastLimit-1 {
		t.Fatalf("cast not kept in billing order: first=%+v last=%+v", credits.Cast[0], credits.Cast[tmdbCastLimit-1])
	}
}

func TestMovieDetailsCacheHitReplacesLegacyCappedCast(t *testing.T) {
	cache := newFileCache(t.TempDir(), 24)
	const tmdbID int64 = 99
	legacy := make([]models.CastMember, legacyTMDBCastLimit)
	for i := range legacy {
		legacy[i] = models.CastMember{ID: int64(i + 1), Name: fmt.Sprintf("Actor %d", i), Order: i}
	}
	cacheID := cacheKey("tmdb", "movie", "details", "v4", "en", strconv.FormatInt(tmdbID, 10))
	if err := cache.set(cacheID, models.Title{ID: "tmdb:movie:99", Name: "Ensemble", TMDBID: tmdbID, Credits: &models.Credits{Cast: legacy}}); err != nil {
		t.Fatal(err)
	}
	if err := cache.set(cacheKey("tmdb", "images", "v10", "en", "movie", "99"), tmdbImagesResult{LogoSelectionVersion: 1}); err != nil {
		t.Fatal(err)
	}
	var creditRequests atomic.Int32
	tmdbHTTP := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{}`
		if strings.Contains(req.URL.Path, "/credits") {
			creditRequests.Add(1)
			body = tmdbCastPayload(20)
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	svc := &Service{client: &tvdbClient{language: "en"}, tmdb: newTMDBClient("tmdb-key", "en", tmdbHTTP, cache), cache: cache}

	for range 2 {
		got, err := svc.getMovieDetailsFromTMDB(context.Background(), models.MovieDetailsQuery{TMDBID: tmdbID})
		if err != nil {
			t.Fatalf("getMovieDetailsFromTMDB: %v", err)
		}
		if got.Credits == nil || len(got.Credits.Cast) != 20 {
			t.Fatalf("cast = %v, want 20 members", got.Credits)
		}
	}
	if n := creditRequests.Load(); n != 1 {
		t.Fatalf("credit requests = %d, want 1", n)
	}
}

func TestCreditsNeedRefreshAndImprove(t *testing.T) {
	eight := &models.Credits{Cast: make([]models.CastMember, legacyTMDBCastLimit)}
	twelve := &models.Credits{Cast: make([]models.CastMember, 12), Crew: []models.CrewMember{}}
	noCrew := &models.Credits{Cast: make([]models.CastMember, 12)}
	if !creditsNeedRefresh(nil) || !creditsNeedRefresh(eight) || creditsNeedRefresh(twelve) || !creditsNeedRefresh(noCrew) {
		t.Fatal("creditsNeedRefresh: want nil, legacy-capped and crew-less lists refreshed only")
	}
	if !creditsImprove(noCrew, twelve) || creditsImprove(twelve, noCrew) {
		t.Fatal("creditsImprove: want crew added to credits cached without it")
	}
	if creditsImprove(eight, eight) || creditsImprove(eight, &models.Credits{}) || !creditsImprove(eight, twelve) || !creditsImprove(nil, eight) {
		t.Fatal("creditsImprove: want writes only for a non-empty list of a different size")
	}
}

func TestFetchCreditsKeepsDirectorsWritersAndProducers(t *testing.T) {
	movie := `{"cast":[{"id":1,"name":"Actor","character":"Neo","order":0}],"crew":[
		{"id":10,"name":"Lana","job":"Director","department":"Directing","profile_path":"/lana.jpg"},
		{"id":10,"name":"Lana","job":"Screenplay","department":"Writing"},
		{"id":10,"name":"Lana","job":"Director","department":"Directing"},
		{"id":11,"name":"Joel","job":"Producer","department":"Production"},
		{"id":12,"name":"Grip","job":"Key Grip","department":"Crew"},
		{"id":0,"name":"Nobody","job":"Director","department":"Directing"}]}`
	tv := `{"cast":[{"id":1,"name":"Actor","order":0,"roles":[{"character":"Jon"}]}],"crew":[
		{"id":20,"name":"Rare","department":"Directing","total_episode_count":1,"jobs":[{"job":"Director","episode_count":1}]},
		{"id":21,"name":"Often","department":"Directing","total_episode_count":9,"jobs":[{"job":"Director","episode_count":9}]},
		{"id":22,"name":"Showrunner","department":"Production","total_episode_count":60,"jobs":[{"job":"Executive Producer","episode_count":60},{"job":"Writer","episode_count":12}]}]}`
	tmdbHTTP := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := movie
		if strings.Contains(req.URL.Path, "aggregate_credits") {
			body = tv
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	client := newTMDBClient("tmdb-key", "en", tmdbHTTP, newFileCache(t.TempDir(), 24))
	credits, err := client.fetchMovieCredits(context.Background(), 603)
	if err != nil {
		t.Fatal(err)
	}
	var jobs []string
	for _, m := range credits.Crew {
		jobs = append(jobs, m.Name+":"+m.Job)
	}
	if strings.Join(jobs, ",") != "Lana:Director,Lana:Screenplay,Joel:Producer" || !strings.HasSuffix(credits.Crew[0].ProfileURL, "/lana.jpg") {
		t.Fatalf("movie crew = %v", credits.Crew)
	}
	credits, err = client.fetchTVCredits(context.Background(), 1399)
	if err != nil {
		t.Fatal(err)
	}
	jobs = nil
	for _, m := range credits.Crew {
		jobs = append(jobs, m.Name+":"+m.Job)
	}
	if strings.Join(jobs, ",") != "Showrunner:Executive Producer,Showrunner:Writer,Often:Director,Rare:Director" {
		t.Fatalf("tv crew = %v", jobs)
	}
	// Without crew in the response the list is empty, not nil: fetched.
	movie = tmdbCastPayload(3)
	credits, err = client.fetchMovieCredits(context.Background(), 604)
	if err != nil || credits.Crew == nil || len(credits.Crew) != 0 {
		t.Fatalf("crew-less credits = %+v, %v", credits, err)
	}
}

// Titles cached before crew was kept get it on their next cache hit, once.
func TestMovieDetailsCacheHitAddsCrew(t *testing.T) {
	cache := newFileCache(t.TempDir(), 24)
	const tmdbID int64 = 98
	cast := make([]models.CastMember, 12)
	for i := range cast {
		cast[i] = models.CastMember{ID: int64(i + 1), Name: fmt.Sprintf("Actor %d", i), Order: i}
	}
	cacheID := cacheKey("tmdb", "movie", "details", "v4", "en", strconv.FormatInt(tmdbID, 10))
	if err := cache.set(cacheID, models.Title{ID: "tmdb:movie:98", Name: "Old Entry", TMDBID: tmdbID, Credits: &models.Credits{Cast: cast}}); err != nil {
		t.Fatal(err)
	}
	if err := cache.set(cacheKey("tmdb", "images", "v10", "en", "movie", "98"), tmdbImagesResult{LogoSelectionVersion: 1}); err != nil {
		t.Fatal(err)
	}
	var creditRequests atomic.Int32
	tmdbHTTP := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{}`
		if strings.Contains(req.URL.Path, "/credits") {
			creditRequests.Add(1)
			body = `{"cast":[{"id":1,"name":"Actor 0","order":0}],"crew":[{"id":7,"name":"Director Person","job":"Director","department":"Directing"}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	svc := &Service{client: &tvdbClient{language: "en"}, tmdb: newTMDBClient("tmdb-key", "en", tmdbHTTP, cache), cache: cache}
	for range 2 {
		got, err := svc.getMovieDetailsFromTMDB(context.Background(), models.MovieDetailsQuery{TMDBID: tmdbID})
		if err != nil {
			t.Fatal(err)
		}
		if got.Credits == nil || len(got.Credits.Crew) != 1 || got.Credits.Crew[0].Job != "Director" {
			t.Fatalf("credits = %+v", got.Credits)
		}
	}
	if n := creditRequests.Load(); n != 1 {
		t.Fatalf("credit requests = %d, want 1", n)
	}
}
