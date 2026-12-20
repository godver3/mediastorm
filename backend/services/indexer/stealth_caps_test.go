package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/stealthproxy"
)

type capsHit struct {
	query    url.Values
	upstream string
}

// capsProxyService wires a stealth indexer named "Test" whose proxy URL points
// at a test server standing in for the proxy. It returns the service and a
// channel that receives each request the fake proxy sees.
func capsProxyService(t *testing.T, caps bool) (*Service, chan capsHit) {
	t.Helper()
	hits := make(chan capsHit, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- capsHit{query: r.URL.Query(), upstream: r.Header.Get(stealthproxy.UpstreamHeader)}
		fmt.Fprint(w, `<caps></caps>`)
	}))
	t.Cleanup(proxy.Close)

	settings := config.DefaultSettings()
	settings.UsenetStealth.ProxyURL = proxy.URL
	settings.Indexers = []config.IndexerConfig{{
		Name:                 "Test",
		URL:                  "https://indexer.example",
		APIKey:               "secret",
		Type:                 "newznab",
		Enabled:              true,
		StealthProxy:         true,
		StealthCapsHandshake: caps,
	}}
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := mgr.Save(settings); err != nil {
		t.Fatal(err)
	}
	return NewService(mgr, nil, nil), hits
}

func waitCaps(t *testing.T, hits chan capsHit) capsHit {
	t.Helper()
	select {
	case h := <-hits:
		return h
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for caps handshake")
		return capsHit{}
	}
}

func TestStealthCapsHandshakeFires(t *testing.T) {
	svc, hits := capsProxyService(t, true)
	svc.maybeStealthCapsHandshake(indexerByName(t, svc, "Test"))

	h := waitCaps(t, hits)
	if got := h.query.Get("t"); got != "caps" {
		t.Fatalf("t = %q, want caps", got)
	}
	if got := h.query.Get("apikey"); got != "secret" {
		t.Fatalf("apikey = %q, want secret", got)
	}
	if h.upstream != "https://indexer.example" {
		t.Fatalf("X-FP-Upstream = %q, want https://indexer.example", h.upstream)
	}
}

func TestStealthCapsHandshakeThrottled(t *testing.T) {
	svc, hits := capsProxyService(t, true)
	idx := indexerByName(t, svc, "Test")
	svc.maybeStealthCapsHandshake(idx)
	waitCaps(t, hits) // first one fires

	// A second call within the interval must not fire again.
	svc.maybeStealthCapsHandshake(idx)
	select {
	case <-hits:
		t.Fatal("caps handshake fired twice within the throttle interval")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestStealthCapsHandshakeDisabled(t *testing.T) {
	svc, hits := capsProxyService(t, false) // caps toggle off
	svc.maybeStealthCapsHandshake(indexerByName(t, svc, "Test"))
	select {
	case <-hits:
		t.Fatal("caps handshake fired while disabled")
	case <-time.After(300 * time.Millisecond):
	}
}

// indexerByName pulls the registered indexer from settings so tests exercise the
// same struct the search path passes to the handshake.
func indexerByName(t *testing.T, s *Service, name string) config.IndexerConfig {
	t.Helper()
	settings, err := s.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, idx := range settings.Indexers {
		if idx.Name == name {
			return idx
		}
	}
	t.Fatalf("indexer %q not found", name)
	return config.IndexerConfig{}
}

// capsXML is a trimmed Treasure Maps caps answer: localised top-level parents
// next to the standard ones, plus families auto-categories ignore.
const capsXML = `<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server title="Test"/>
  <searching><search available="yes" supportedParams="q"/></searching>
  <categories>
    <category id="3000" name="Audio"><subcat id="3130" name="Audiobook - DE"/></category>
    <category id="2000" name="Movies"><subcat id="2040" name="HD"/></category>
    <category id="2100" name="Movies - DE"><subcat id="2140" name="HD"/></category>
    <category id="5000" name="TV"><subcat id="5070" name="Anime"/></category>
    <category id="5100" name="TV - DE"><subcat id="5170" name="Anime"/></category>
    <category id="5200" name="TV - ES"/>
    <category id="7100" name="Books - DE"/>
    <category id="100010" name="TV Shows (German)"/>
    <category id="100020" name="Filme"/>
    <category id="100030" name="Music"/>
  </categories>
</caps>`

func TestParseCapsCategoryFamilies(t *testing.T) {
	movie, tv, err := parseCapsCategoryFamilies(strings.NewReader(capsXML))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(movie, ","); got != "2000,2100,100020" {
		t.Fatalf("movie = %q, want 2000,2100,100020", got)
	}
	if got := strings.Join(tv, ","); got != "5000,5100,5200,100010" {
		t.Fatalf("tv = %q, want 5000,5100,5200,100010", got)
	}
}

func TestParseCapsCategoryFamiliesRejectsError(t *testing.T) {
	if _, _, err := parseCapsCategoryFamilies(strings.NewReader(`<error code="100" description="Incorrect user credentials"/>`)); err == nil {
		t.Fatal("want an error for a Newznab error answer")
	}
}

// capsSearchIndexer serves t=caps with capsBody (status capsStatus) and any
// other request with one RSS item, recording the query of the last search and
// counting caps requests. It is wired as both the indexer and the stealth
// proxy, like captureIndexer.
func capsSearchIndexer(t *testing.T, svc *Service, capsStatus int, capsBody string) (config.IndexerConfig, *url.Values, *atomic.Int32) {
	t.Helper()
	srv := newCapsSearchServer(t, svc, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(capsStatus)
		fmt.Fprint(w, capsBody)
	}, 0)
	return srv.idx, &srv.last, &srv.capsHits
}

// capsSearchServer is a fake stealth indexer (also wired as the proxy) whose
// caps answer comes from capsHandler and whose searches answer after
// searchDelay with one RSS item, recording each search's cat parameter.
type capsSearchServer struct {
	idx      config.IndexerConfig
	capsHits atomic.Int32
	mu       sync.Mutex
	last     url.Values
	cats     []string
}

func newCapsSearchServer(t *testing.T, svc *Service, capsHandler http.HandlerFunc, searchDelay time.Duration) *capsSearchServer {
	t.Helper()
	srv := &capsSearchServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			srv.capsHits.Add(1)
			capsHandler(w, r)
			return
		}
		time.Sleep(searchDelay)
		srv.mu.Lock()
		srv.last = r.URL.Query()
		srv.cats = append(srv.cats, r.URL.Query().Get("cat"))
		srv.mu.Unlock()
		fmt.Fprint(w, `<rss><channel><item><title>X</title><guid>g</guid><link>http://e/1.nzb</link></item></channel></rss>`)
	}))
	t.Cleanup(server.Close)
	settings, err := svc.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	settings.UsenetStealth.ProxyURL = server.URL
	if err := svc.cfg.Save(settings); err != nil {
		t.Fatal(err)
	}
	srv.idx = config.IndexerConfig{Name: "Test", URL: server.URL, APIKey: "secret", Type: "newznab", Enabled: true,
		StealthProxy: true, StealthAutoCategories: true}
	return srv
}

func TestStealthAutoCategoriesFromCaps(t *testing.T) {
	svc := stealthQueryService(t)
	idx, q, capsHits := capsSearchIndexer(t, svc, http.StatusOK, capsXML)

	// The first search waits for the caps handshake it triggers.
	if _, err := svc.searchTorznab(t.Context(), idx, SearchOptions{Query: "Some Show S01E03", MediaType: "series"}); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("cat"); got != "5000,5100,5200,100010" {
		t.Fatalf("series cat = %q, want 5000,5100,5200,100010", got)
	}
	if _, err := svc.searchTorznab(t.Context(), idx, SearchOptions{Query: "Some Movie", MediaType: "movie"}); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("cat"); got != "2000,2100,100020" {
		t.Fatalf("movie cat = %q, want 2000,2100,100020", got)
	}
	if n := capsHits.Load(); n != 1 {
		t.Fatalf("caps requests = %d, want 1 (throttled)", n)
	}
}

func TestStealthAutoCategoriesFallBackWithoutCaps(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"error status", http.StatusInternalServerError, "oops"},
		{"newznab error", http.StatusOK, `<error code="100" description="Incorrect user credentials"/>`},
		{"no movie or tv", http.StatusOK, `<caps><categories><category id="3000" name="Audio"/></categories></caps>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := stealthQueryService(t)
			idx, q, _ := capsSearchIndexer(t, svc, tc.status, tc.body)
			if _, err := svc.searchTorznab(t.Context(), idx, SearchOptions{Query: "Some Show", MediaType: "series"}); err != nil {
				t.Fatal(err)
			}
			if got := q.Get("cat"); got != "5000" {
				t.Fatalf("cat = %q, want the standard 5000", got)
			}
		})
	}
}

func TestStealthAutoCategoriesWaitIsBounded(t *testing.T) {
	old := stealthCapsWait
	stealthCapsWait = 50 * time.Millisecond
	t.Cleanup(func() { stealthCapsWait = old })

	svc := stealthQueryService(t)
	idx := config.IndexerConfig{Name: "Slow", URL: "https://indexer.example", StealthProxy: true, StealthAutoCategories: true}
	key := stealthCapsKey(idx)
	if svc.startStealthCaps(key, true) == nil {
		t.Fatal("want a handshake to start")
	}
	start := time.Now()
	if got, _ := svc.stealthAutoCategories(t.Context(), idx, "series"); got != "5000" {
		t.Fatalf("cat = %q, want 5000 while caps are pending", got)
	}
	if waited := time.Since(start); waited < 40*time.Millisecond {
		t.Fatalf("waited %s, want the search to wait for pending caps", waited)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("waited %s for pending caps, want about stealthCapsWait", waited)
	}
}

func TestStealthCapsFailureKeepsCategoriesAndRetries(t *testing.T) {
	svc := stealthQueryService(t)
	key := "k"
	done := svc.startStealthCaps(key, true)
	svc.finishStealthCaps(key, done, []string{"2000", "2100"}, []string{"5000", "5100"}, true)

	// A later failed handshake keeps the known categories ...
	svc.stealthCaps[key].at = time.Now().Add(-stealthCapsInterval - time.Minute)
	done = svc.startStealthCaps(key, true)
	if done == nil {
		t.Fatal("want a handshake after the interval")
	}
	svc.finishStealthCaps(key, done, nil, nil, false)
	if cats := svc.stealthCapsCategories(key, "5000").cats; strings.Join(cats, ",") != "5000,5100" {
		t.Fatalf("tv after failure = %v, want 5000,5100 kept", cats)
	}
	// ... and, with categories known, waits the full interval again.
	svc.stealthCaps[key].at = time.Now().Add(-stealthCapsRetryInterval - time.Minute)
	if svc.startStealthCaps(key, true) != nil {
		t.Fatal("want no retry before the full interval while categories are known")
	}

	// Without categories, a failure is retried after the shorter interval.
	other := "other"
	done = svc.startStealthCaps(other, true)
	svc.finishStealthCaps(other, done, nil, nil, false)
	if svc.startStealthCaps(other, true) != nil {
		t.Fatal("want no immediate retry")
	}
	svc.stealthCaps[other].at = time.Now().Add(-stealthCapsRetryInterval - time.Minute)
	if svc.startStealthCaps(other, true) == nil {
		t.Fatal("want a retry after stealthCapsRetryInterval when no categories are known")
	}
}

func TestStealthCapsWanted(t *testing.T) {
	base := config.IndexerConfig{Name: "T", URL: "https://i.example", StealthProxy: true}
	auto := base
	auto.StealthAutoCategories = true
	if !stealthCapsWanted(auto) {
		t.Fatal("auto-categories without configured categories need caps")
	}
	configured := auto
	configured.Categories = "5000,5100"
	if stealthCapsWanted(configured) {
		t.Fatal("configured categories need no caps when the caps toggle is off")
	}
	capsOn := configured
	capsOn.StealthCapsHandshake = true
	if !stealthCapsWanted(capsOn) {
		t.Fatal("the caps toggle always wants caps")
	}
	noProxy := auto
	noProxy.StealthProxy = false
	if stealthCapsWanted(noProxy) {
		t.Fatal("no caps without stealth routing")
	}
}

// setIndexerTimeout sets the search timeout the caps wait must not use up.
func setIndexerTimeout(t *testing.T, svc *Service, d time.Duration) {
	t.Helper()
	settings, err := svc.cfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	settings.Streaming.IndexerTimeoutSec = d.Seconds()
	if err := svc.cfg.Save(settings); err != nil {
		t.Fatal(err)
	}
}

func TestStealthAutoCategoriesSlowCapsKeepSearchBudget(t *testing.T) {
	svc := stealthQueryService(t)
	srv := newCapsSearchServer(t, svc, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		fmt.Fprint(w, capsXML)
	}, 300*time.Millisecond)
	// Caps (0.4 s) plus search (0.3 s) exceed the 0.5 s search timeout; the
	// wait for caps must not count against it.
	setIndexerTimeout(t, svc, 500*time.Millisecond)

	if _, err := svc.searchTorznab(t.Context(), srv.idx, SearchOptions{Query: "Some Show", MediaType: "series"}); err != nil {
		t.Fatalf("search failed after waiting for caps: %v", err)
	}
	if got := srv.last.Get("cat"); got != "5000,5100,5200,100010" {
		t.Fatalf("cat = %q, want the caps categories", got)
	}
}

func TestStealthAutoCategoriesHangingCapsFallBack(t *testing.T) {
	old := stealthCapsWait
	stealthCapsWait = 100 * time.Millisecond
	t.Cleanup(func() { stealthCapsWait = old })

	svc := stealthQueryService(t)
	release := make(chan struct{})
	srv := newCapsSearchServer(t, svc, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}, 0)
	t.Cleanup(func() { close(release) }) // runs before the server closes
	setIndexerTimeout(t, svc, 500*time.Millisecond)

	if _, err := svc.searchTorznab(t.Context(), srv.idx, SearchOptions{Query: "Some Show", MediaType: "series"}); err != nil {
		t.Fatalf("search failed while caps hang: %v", err)
	}
	if got := srv.last.Get("cat"); got != "5000" {
		t.Fatalf("cat = %q, want the standard 5000 while caps hang", got)
	}
}

func TestStealthAutoCategoriesConcurrentFirstSearches(t *testing.T) {
	svc := stealthQueryService(t)
	srv := newCapsSearchServer(t, svc, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		fmt.Fprint(w, capsXML)
	}, 0)

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := svc.searchTorznab(t.Context(), srv.idx, SearchOptions{Query: fmt.Sprintf("Show %d", i), MediaType: "series"})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := srv.capsHits.Load(); n != 1 {
		t.Fatalf("caps requests = %d, want 1", n)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.cats) != 5 {
		t.Fatalf("searches = %d, want 5", len(srv.cats))
	}
	for _, cat := range srv.cats {
		if cat != "5000,5100,5200,100010" {
			t.Fatalf("cat = %q, want the caps categories for every first search", cat)
		}
	}
}

func TestStealthCapsBareAmpersand(t *testing.T) {
	svc := stealthQueryService(t)
	body := `<caps><categories><category id="5000" name="TV"/><category id="5100" name="TV - DE & AT"/></categories></caps>`
	idx, q, _ := capsSearchIndexer(t, svc, http.StatusOK, body)
	if _, err := svc.searchTorznab(t.Context(), idx, SearchOptions{Query: "Some Show", MediaType: "series"}); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("cat"); got != "5000,5100" {
		t.Fatalf("cat = %q, want 5000,5100 despite the bare ampersand", got)
	}
}

func TestStealthCapsWithoutVideoCategoriesIsNoFailure(t *testing.T) {
	svc := stealthQueryService(t)
	idx, q, _ := capsSearchIndexer(t, svc, http.StatusOK, `<caps><categories><category id="3000" name="Audio"/></categories></caps>`)
	if _, err := svc.searchTorznab(t.Context(), idx, SearchOptions{Query: "Some Show", MediaType: "series"}); err != nil {
		t.Fatal(err)
	}
	if got := q.Get("cat"); got != "5000" {
		t.Fatalf("cat = %q, want the standard 5000", got)
	}
	key := stealthCapsKey(idx)
	svc.stealthCapsMu.Lock()
	st := svc.stealthCaps[key]
	failed, known := st.failures > 0, st.known
	st.at = time.Now().Add(-stealthCapsRetryInterval - time.Minute)
	svc.stealthCapsMu.Unlock()
	if failed || !known {
		t.Fatalf("failed=%v known=%v, want a read answer that is no failure", failed, known)
	}
	if svc.startStealthCaps(key, true) != nil {
		t.Fatal("want the full interval before the next handshake, not the failure retry")
	}
}

func TestStealthCapsRefreshDoesNotWait(t *testing.T) {
	old := stealthCapsWait
	stealthCapsWait = 2 * time.Second
	t.Cleanup(func() { stealthCapsWait = old })

	svc := stealthQueryService(t)
	idx := config.IndexerConfig{Name: "T", URL: "https://i.example", StealthProxy: true, StealthAutoCategories: true}
	key := stealthCapsKey(idx)
	done := svc.startStealthCaps(key, true)
	svc.finishStealthCaps(key, done, nil, []string{"5000", "5100"}, true) // TV only
	svc.stealthCaps[key].at = time.Now().Add(-stealthCapsInterval - time.Minute)
	if svc.startStealthCaps(key, true) == nil { // refresh in flight, never finished here
		t.Fatal("want a refresh after the interval")
	}

	start := time.Now()
	if got, _ := svc.stealthAutoCategories(t.Context(), idx, "movie"); got != "2000" {
		t.Fatalf("movie cat = %q, want the standard 2000", got)
	}
	if got, _ := svc.stealthAutoCategories(t.Context(), idx, "series"); got != "5000,5100" {
		t.Fatalf("series cat = %q, want the known 5000,5100", got)
	}
	if waited := time.Since(start); waited > 500*time.Millisecond {
		t.Fatalf("waited %s during a refresh, want no wait once caps are known", waited)
	}
}

func TestStealthAutoCategoriesWaitEndsWithContext(t *testing.T) {
	old := stealthCapsWait
	stealthCapsWait = 5 * time.Second
	t.Cleanup(func() { stealthCapsWait = old })

	svc := stealthQueryService(t)
	idx := config.IndexerConfig{Name: "T", URL: "https://i.example", StealthProxy: true, StealthAutoCategories: true}
	if svc.startStealthCaps(stealthCapsKey(idx), true) == nil {
		t.Fatal("want a handshake to start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if got, _ := svc.stealthAutoCategories(ctx, idx, "series"); got != "5000" {
		t.Fatalf("cat = %q, want 5000", got)
	}
	if waited := time.Since(start); waited < 40*time.Millisecond || waited > time.Second {
		t.Fatalf("waited %s, want it to end with the context (~50ms)", waited)
	}
}

func TestStealthCapsKeyFollowsIndexerEdits(t *testing.T) {
	base := config.IndexerConfig{Name: "T", URL: "https://i.example/", APIKey: "old"}
	same := base
	same.URL = "https://i.example"
	if stealthCapsKey(base) != stealthCapsKey(same) {
		t.Fatal("a trailing slash must not change the key")
	}
	for _, edit := range []func(*config.IndexerConfig){
		func(c *config.IndexerConfig) { c.APIKey = "new" },
		func(c *config.IndexerConfig) { c.URL = "https://other.example" },
		func(c *config.IndexerConfig) { c.Name = "U" },
	} {
		edited := base
		edit(&edited)
		if stealthCapsKey(edited) == stealthCapsKey(base) {
			t.Fatalf("edit %+v kept the caps key", edited)
		}
	}
}
