package indexer

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"novastream/services/debrid"
	"novastream/utils/filter"
)

// A remake or reboot often shares its name with an older series, and
// releases of the older one carry no year ("Show.S01E02"), while the new
// one's do ("Show.2026.S01E02"): scene naming adds the year to tell the newer
// series apart. Such yearless releases pass the year filter (a missing year is
// neutral) and could outrank the real ones. When the metadata knows another
// series of the same name from another year, releases naming the expected
// year are preferred over those without one.

const (
	titleCollisionTimeout  = 4 * time.Second
	titleCollisionCacheTTL = 12 * time.Hour
	titleCollisionCacheMax = 2000
)

type titleCollisionEntry struct {
	shared    bool
	expiresAt time.Time
}

type titleCollisionCache struct {
	mu      sync.Mutex
	entries map[string]titleCollisionEntry
}

func (c *titleCollisionCache) get(key string, now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || now.After(e.expiresAt) {
		return false, false
	}
	return e.shared, true
}

func (c *titleCollisionCache) put(key string, shared bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]titleCollisionEntry{}
	}
	if len(c.entries) >= titleCollisionCacheMax {
		for k, e := range c.entries {
			if now.After(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= titleCollisionCacheMax {
			c.entries = map[string]titleCollisionEntry{}
		}
	}
	c.entries[key] = titleCollisionEntry{shared: shared, expiresAt: now.Add(titleCollisionCacheTTL)}
}

// withSeriesNameCheck starts, for a series search with a known year, the
// lookup of whether another series shares its name, and stores a function
// waiting for the answer in opts. The lookup runs while the indexers are
// searched; ranking asks for the answer only once results are in.
func (s *Service) withSeriesNameCheck(ctx context.Context, opts SearchOptions) SearchOptions {
	if opts.seriesNameShared != nil || s.metadata == nil || !strings.EqualFold(strings.TrimSpace(opts.MediaType), "series") {
		return opts
	}
	parsed := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	year := opts.Year
	if year == 0 {
		year = parsed.Year
	}
	name := strings.TrimSpace(parsed.Title)
	if name == "" || year <= 0 {
		return opts
	}
	key := collisionName(name) + "|" + strconv.Itoa(year)
	if shared, ok := s.titleCollisions.get(key, time.Now()); ok {
		opts.seriesNameShared = func() bool { return shared }
		return opts
	}
	done := make(chan bool, 1)
	go func() {
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), titleCollisionTimeout)
		defer cancel()
		shared, ok := s.seriesNameSharedWithOtherYear(lookupCtx, name, year)
		if ok {
			s.titleCollisions.put(key, shared, time.Now())
		}
		done <- shared
	}()
	var once sync.Once
	var result bool
	opts.seriesNameShared = func() bool {
		once.Do(func() {
			select {
			case result = <-done:
			case <-time.After(titleCollisionTimeout):
			}
		})
		return result
	}
	return opts
}

// seriesNameSharedWithOtherYear reports whether the metadata lists a series
// named like name (its title or original title) that started in a year other
// than year. ok is false when the lookup failed, so nothing is remembered.
func (s *Service) seriesNameSharedWithOtherYear(ctx context.Context, name string, year int) (shared, ok bool) {
	results, err := s.metadata.Search(ctx, name, "series")
	if err != nil {
		log.Printf("[indexer] series name check failed query=%q err=%v", name, err)
		return false, false
	}
	want := collisionName(name)
	for _, r := range results {
		t := r.Title
		if t.Year <= 0 || absInt(t.Year-year) <= filter.MaxYearDifference {
			continue
		}
		if collisionName(t.Name) == want || collisionName(t.OriginalName) == want {
			log.Printf("[indexer] series %q (%d) shares its name with %q (%d): releases naming %d are preferred over those without a year", name, year, t.Name, t.Year, year)
			return true, true
		}
	}
	return false, true
}

// collisionName reduces a title to lowercase letters and digits (diacritics
// transliterated), so "Stolz und Vorurteil" and "Stolz.und.Vorurteil" compare equal.
func collisionName(title string) string {
	folded := normalizeToASCII(title)
	var b strings.Builder
	for _, r := range strings.ToLower(folded) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// nameShared reports the answer of the series name check, false when there
// was none.
func (o SearchOptions) nameShared() bool {
	return o.seriesNameShared != nil && o.seriesNameShared()
}
