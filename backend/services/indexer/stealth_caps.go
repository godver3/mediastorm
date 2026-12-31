package indexer

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/httpheaders"
	"novastream/internal/indexerpace"
	"novastream/internal/providerbreaker"
	"novastream/internal/stealthproxy"
	"novastream/internal/urlredact"
	"novastream/models"
)

// stealthCapsInterval bounds how often a stealth indexer performs a t=caps
// handshake. A real Prowlarr fetches an indexer's capabilities when it is added
// and then only occasionally; repeating caps on every search would itself be a
// tell, so we throttle to one handshake per indexer per interval.
const stealthCapsInterval = 6 * time.Hour

// stealthCapsRetryInterval is the first, shorter throttle after a handshake
// request that failed (no caps answer read) while auto-categories still need
// the indexer's categories, so they do not fall back to the standard parent
// for a whole stealthCapsInterval. Each further failure doubles it, up to
// stealthCapsInterval. A caps answer without movie or TV categories is not a
// failure and waits the full interval, and so does a failure when only the
// caps toggle wants caps.
const stealthCapsRetryInterval = 30 * time.Minute

// stealthCapsForget drops the state of an indexer no search asked for caps
// for this long (an edited indexer leaves its old key behind).
const stealthCapsForget = 7 * 24 * time.Hour

// stealthCapsMaxBody bounds the caps response read (indexers with many
// categories and genres answer with a few hundred KB).
const stealthCapsMaxBody = 16 << 20

// stealthCapsWait bounds how long a search with auto-categories waits for the
// indexer's first caps handshake (in flight) before it falls back to the
// standard Newznab parent. It runs before the indexer timeout setting starts
// (a caller's own deadline still covers it). A variable for tests.
var stealthCapsWait = 3 * time.Second

// stealthCapsState is one indexer's caps handshake: when it last ran, the
// attempt in flight (done is closed when it finishes), how many attempts in a
// row failed, whether a caps answer was ever read (known) and the top-level
// categories per media family it listed.
type stealthCapsState struct {
	at       time.Time
	failures int
	known    bool
	done     chan struct{}
	movie    []string
	tv       []string
}

// stealthCapsView is what a search reads of an indexer's caps state.
type stealthCapsView struct {
	cats     []string
	known    bool
	failures int
	done     chan struct{}
}

// stealthCapsWanted reports whether idx performs caps handshakes: when the
// caps toggle is on, or when auto-categories need the indexer's categories
// (no Categories configured).
func stealthCapsWanted(idx config.IndexerConfig) bool {
	if idx.StealthCapsHandshakeEnabled() {
		return true
	}
	return idx.StealthAutoCategoriesEnabled() && strings.TrimSpace(idx.Categories) == ""
}

// stealthCapsKey identifies an indexer's caps by name, URL and API key, so an
// edited indexer (a fixed key included) starts a fresh handshake instead of
// waiting out the throttle of the old one. The key never leaves memory.
func stealthCapsKey(idx config.IndexerConfig) string {
	return idx.Name + "\x00" + strings.TrimRight(strings.TrimSpace(idx.URL), "/") + "\x00" + strings.TrimSpace(idx.APIKey)
}

// maybeStealthCapsHandshake fires a Newznab t=caps request through the stealth
// proxy for idx, at most once per stealthCapsInterval. A real
// Prowlarr/Radarr stack performs a caps handshake; mediastorm historically never
// did, which was a residual tell distinguishing it from an *arr stack. The
// request is best-effort and detached from the caller: failures are ignored and
// it never fails the search. The top-level categories it reports are kept for
// auto-categories (see stealthAutoCategories). It is a no-op unless the indexer
// wants caps (stealthCapsWanted) and is actually routed through the proxy.
func (s *Service) maybeStealthCapsHandshake(idx config.IndexerConfig) {
	if s == nil || !stealthCapsWanted(idx) {
		return
	}
	key := stealthCapsKey(idx)
	autoCategories := idx.StealthAutoCategoriesEnabled() && strings.TrimSpace(idx.Categories) == ""
	done := s.startStealthCaps(key, autoCategories)
	if done == nil {
		return
	}
	// Fail closed like the search path: an opted-in indexer is only ever contacted
	// through the proxy, never directly. The endpoint is never empty for an
	// opted-in indexer (it falls back to the managed default).
	proxy := s.stealthProxyEndpoint()
	go func() {
		movie, tv, ok := s.doStealthCapsHandshake(idx, proxy)
		s.finishStealthCaps(key, done, movie, tv, ok)
	}()
}

// startStealthCaps records a handshake for key as started when one is due and
// none is in flight, returning the channel to close when it finishes (nil when
// no handshake is due), so a burst of concurrent searches fires only one.
// autoCategories says the indexer's categories are needed: then a failure
// before any caps were read is retried sooner (see stealthCapsRetryInterval).
func (s *Service) startStealthCaps(key string, autoCategories bool) chan struct{} {
	now := time.Now()
	s.stealthCapsMu.Lock()
	defer s.stealthCapsMu.Unlock()
	if s.stealthCaps == nil {
		s.stealthCaps = make(map[string]*stealthCapsState)
	}
	st := s.stealthCaps[key]
	if st == nil {
		for k, old := range s.stealthCaps {
			if old.done == nil && now.Sub(old.at) > stealthCapsForget {
				delete(s.stealthCaps, k)
			}
		}
		st = &stealthCapsState{}
		s.stealthCaps[key] = st
	}
	if st.done != nil {
		return nil
	}
	if !st.at.IsZero() {
		interval := stealthCapsInterval
		if autoCategories && st.failures > 0 && !st.known {
			interval = stealthCapsRetryInterval << min(st.failures-1, 4)
			interval = min(interval, stealthCapsInterval)
		}
		if now.Sub(st.at) < interval {
			return nil
		}
	}
	st.at = now
	st.done = make(chan struct{})
	return st.done
}

// finishStealthCaps stores the categories of a handshake that read a caps answer
// (ok; a failed one keeps the previous ones) and releases the searches waiting
// for it.
func (s *Service) finishStealthCaps(key string, done chan struct{}, movie, tv []string, ok bool) {
	s.stealthCapsMu.Lock()
	defer s.stealthCapsMu.Unlock()
	if st := s.stealthCaps[key]; st != nil && st.done == done {
		if ok {
			st.failures = 0
			st.known = true
			st.movie, st.tv = movie, tv
		} else {
			st.failures++
		}
		st.done = nil
	}
	close(done)
}

// stealthCapsCategories returns the categories the last caps listed for the
// family of the standard parent def ("2000" or "5000"), whether any caps answer
// was read, how many attempts in a row failed, and the handshake in flight, if
// any.
func (s *Service) stealthCapsCategories(key, def string) stealthCapsView {
	s.stealthCapsMu.Lock()
	defer s.stealthCapsMu.Unlock()
	st := s.stealthCaps[key]
	if st == nil {
		return stealthCapsView{}
	}
	v := stealthCapsView{cats: st.tv, known: st.known, failures: st.failures, done: st.done}
	if def == "2000" {
		v.cats = st.movie
	}
	return v
}

// stealthAutoCategories returns the cat parameter auto-categories send for
// mediaType: the indexer's top-level categories of that family from its caps
// (indexers such as Treasure Maps keep localised releases in parents of their
// own, e.g. 5100 "TV - DE", that the standard parent does not include), else
// the standard Newznab parent. The indexer's first handshake, while it is in
// flight, makes a search wait, bounded by stealthCapsWait and ctx; retries
// after a failure and later refreshes never do. pending reports that the search
// stopped waiting before the first handshake finished, so it uses the standard
// parent although the indexer's own categories may follow shortly.
func (s *Service) stealthAutoCategories(ctx context.Context, idx config.IndexerConfig, mediaType string) (cat string, pending bool) {
	def := defaultNewznabCategory(mediaType)
	if def == "" || s == nil {
		return def, false
	}
	key := stealthCapsKey(idx)
	v := s.stealthCapsCategories(key, def)
	if !v.known && v.failures == 0 && v.done != nil {
		timer := time.NewTimer(stealthCapsWait)
		select {
		case <-v.done:
		case <-ctx.Done():
			pending = true
		case <-timer.C:
			pending = true
		}
		timer.Stop()
		v = s.stealthCapsCategories(key, def)
		pending = pending && !v.known
	}
	if len(v.cats) == 0 {
		return def, pending
	}
	return strings.Join(v.cats, ","), false
}

// doStealthCapsHandshake issues the actual t=caps request through the proxy
// and returns the top-level categories per family (ok is false when no caps
// answer could be read; an answer without movie or TV categories is ok). It
// mirrors fetchTorznab's base-URL normalisation and fail-closed routing: an
// opted-in indexer is never contacted directly, so a routing failure drops the
// handshake silently.
func (s *Service) doStealthCapsHandshake(idx config.IndexerConfig, proxy string) (movie, tv []string, ok bool) {
	endpoint := strings.TrimSpace(idx.URL)
	if endpoint == "" {
		return nil, nil, false
	}
	trimmed := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(strings.ToLower(trimmed), "/api") {
		endpoint = trimmed + "/api"
	} else {
		endpoint = trimmed
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, nil, false
	}

	params := url.Values{}
	params.Set("apikey", idx.APIKey)
	params.Set("t", "caps")

	capsURL := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: path.Join(u.Path, "")}
	if err := indexerpace.Wait(context.Background(), u.Hostname(), indexerpace.Search); err != nil {
		log.Printf("[stealthproxy] caps handshake for %s not sent: %v", idx.Name, err)
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, capsURL.String(), nil)
	if err != nil {
		return nil, nil, false
	}
	httpheaders.SetIndexerSearchHeaders(req, idx.UserAgent)
	req.URL.RawQuery = params.Encode()

	if err := stealthproxy.Rewrite(req, proxy); err != nil {
		return nil, nil, false
	}

	resp, err := s.httpc.Do(req)
	if err != nil {
		log.Printf("[stealthproxy] caps handshake for %s failed: %v", idx.Name, urlredact.Error(err))
		return nil, nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, stealthCapsMaxBody))
		if resp.StatusCode == http.StatusTooManyRequests && indexerpace.Paced(u.Hostname()) {
			breaker := s.providerBreaker
			if breaker == nil {
				breaker = providerbreaker.Shared()
			}
			indexerpace.RecordRateLimit(breaker, idx.Name, u.Hostname(), resp.Header)
		}
		log.Printf("[stealthproxy] caps handshake for %s -> %s", idx.Name, resp.Status)
		return nil, nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, stealthCapsMaxBody))
	if err != nil {
		log.Printf("[stealthproxy] caps handshake for %s -> %s, reading caps failed: %v", idx.Name, resp.Status, urlredact.Error(err))
		return nil, nil, false
	}
	if msg, isErr := ParseNewznabError(body); isErr {
		log.Printf("[stealthproxy] caps handshake for %s -> %s, indexer error: %s", idx.Name, resp.Status, msg)
		return nil, nil, false
	}
	// Indexers send unescaped ampersands in names; repair them like the search
	// path does instead of losing the whole answer.
	body, _ = sanitizeXMLAmpersands(body)
	movie, tv, err = parseCapsCategoryFamilies(bytes.NewReader(body))
	if err != nil {
		log.Printf("[stealthproxy] caps handshake for %s -> %s, unreadable caps: %v", idx.Name, resp.Status, err)
		return nil, nil, false
	}
	if len(movie) == 0 && len(tv) == 0 {
		// A valid answer: auto-categories keep the standard parents, and the
		// next handshake waits the full interval.
		log.Printf("[stealthproxy] caps handshake for %s -> %s, no movie or TV categories", idx.Name, resp.Status)
		return nil, nil, true
	}
	log.Printf("[stealthproxy] caps handshake for %s -> %s (movie categories %s, TV categories %s)",
		idx.Name, resp.Status, strings.Join(movie, ","), strings.Join(tv, ","))
	return movie, tv, true
}

// newznabCaps is the part of a Newznab t=caps answer auto-categories use.
type newznabCaps struct {
	XMLName    xml.Name `xml:"caps"`
	Categories []struct {
		ID   string `xml:"id,attr"`
		Name string `xml:"name,attr"`
	} `xml:"categories>category"`
}

// parseCapsCategoryFamilies reads a t=caps answer and returns its top-level
// movie and TV categories in ascending order (subcategories are covered by
// their parent in a search).
func parseCapsCategoryFamilies(r io.Reader) (movie, tv []string, err error) {
	var caps newznabCaps
	if err := xml.NewDecoder(r).Decode(&caps); err != nil {
		return nil, nil, fmt.Errorf("decode caps: %w", err)
	}
	var movieIDs, tvIDs []int
	seen := make(map[int]bool)
	for _, cat := range caps.Categories {
		id, err := strconv.Atoi(strings.TrimSpace(cat.ID))
		if err != nil || id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		switch capsCategoryFamily(id, cat.Name) {
		case "movie":
			movieIDs = append(movieIDs, id)
		case "tv":
			tvIDs = append(tvIDs, id)
		}
	}
	return sortedCategoryIDs(movieIDs), sortedCategoryIDs(tvIDs), nil
}

// capsCategoryFamily sorts a top-level category into movies or TV: by the
// Newznab ranges (2000-2999 movies, 5000-5999 TV, which also hold localised
// parents such as 2100 "Movies - DE"), and for custom ids outside them (100000
// and up on newznab-based indexers) by the name, in English and the common
// localised forms. Adult categories are never included.
func capsCategoryFamily(id int, name string) string {
	switch {
	case id >= 2000 && id < 3000:
		return "movie"
	case id >= 5000 && id < 6000:
		return "tv"
	case id >= 100000:
		n := strings.ToLower(strings.TrimSpace(name))
		for _, adult := range []string{"xxx", "adult", "porn", "erotic"} {
			if strings.Contains(n, adult) {
				return ""
			}
		}
		switch {
		case hasAnyPrefix(n, "tv", "serie", "séries", "television", "télévision", "fernseh"):
			return "tv"
		case hasAnyPrefix(n, "movie", "film", "película", "pelicula", "kino", "cine"):
			return "movie"
		}
	}
	return ""
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func sortedCategoryIDs(ids []int) []string {
	if len(ids) == 0 {
		return nil
	}
	sort.Ints(ids)
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.Itoa(id)
	}
	return out
}

// markSearchIncomplete flags results so the caches above keep them only
// briefly (see searchResultsIncomplete).
func markSearchIncomplete(results []models.NZBResult) {
	for i := range results {
		if results[i].Attributes == nil {
			results[i].Attributes = make(map[string]string)
		}
		results[i].Attributes["searchIncomplete"] = "true"
	}
}
