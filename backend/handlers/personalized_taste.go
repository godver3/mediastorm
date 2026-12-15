package handlers

import (
	"context"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

// The taste profile is the long-term view of a profile's viewing: every
// watched title (decayed by age), abandoned movies and hidden starts as
// negative signal, and the watchlist as weak intent. It re-ranks the
// "Recommended For You" candidates and names the discovery rows.
const (
	tasteHalfLifeDays       = 120.0
	tasteMaxSignalTitles    = 40
	tasteSignalConcurrency  = 6
	tasteProfileCacheTTL    = 30 * time.Minute
	tasteAbandonAfter       = 14 * 24 * time.Hour
	tasteAbandonMaxPercent  = 40.0
	tasteAbandonMinPercent  = 2.0
	tasteWatchlistWeight    = 0.4
	tasteProgressWeight     = 0.6
	tasteAbandonedWeight    = -0.8
	tasteHiddenStartWeight  = -1.0
	tasteMaxEpisodeBoost    = 2.5
	tasteEpisodeBoostFactor = 0.15
)

type tasteSignalsService interface {
	TasteSignals(ctx context.Context, mediaType string, tmdbID int64) (metadatapkg.TasteSignals, error)
}

// tasteEntry is one title's contribution; Weight < 0 is a negative signal.
type tasteEntry struct {
	Key       string
	MediaType string
	TMDBID    int64
	Title     string
	Activity  time.Time
	Weight    float64
	Source    string // watched, progress, watchlist, abandoned, hidden
	Episodes  int
}

type tastePerson struct {
	ID        int64
	Name      string
	Director  bool
	MediaType string
	Weight    float64
	Titles    int
}

type tasteProfile struct {
	Entries    []tasteEntry
	Signals    map[string]metadatapkg.TasteSignals
	Genres     map[string]float64 // "movie:878" → weight
	GenreNames map[string]string
	Keywords   map[int64]float64
	People     map[int64]*tastePerson
	maxGenre   float64
}

type forYouShelvesCacheEntry struct {
	shelves   []models.ShelfConfig
	expiresAt time.Time
}

type tasteProfileCacheEntry struct {
	profile   *tasteProfile
	expiresAt time.Time
}

func tasteDecay(activity, now time.Time) float64 {
	if activity.IsZero() {
		return 0.3
	}
	days := now.Sub(activity).Hours() / 24
	if days < 0 {
		days = 0
	}
	return max(0.1, math.Pow(0.5, days/tasteHalfLifeDays))
}

func tasteKey(mediaType string, tmdbID int64) string {
	return mediaType + ":tmdb:" + strconv.FormatInt(tmdbID, 10)
}

// collectTasteEntries folds history, progress and watchlist into one weighted
// entry per title. Episodes collapse onto their series.
func collectTasteEntries(history []models.WatchHistoryItem, progress []models.PlaybackProgress, watchlist []models.WatchlistItem, now time.Time) []tasteEntry {
	byKey := make(map[string]*tasteEntry)
	upsert := func(mediaType string, tmdbID int64, title string, activity time.Time, source string) *tasteEntry {
		if mediaType == "" || tmdbID <= 0 {
			return nil
		}
		key := tasteKey(mediaType, tmdbID)
		entry := byKey[key]
		if entry == nil {
			entry = &tasteEntry{Key: key, MediaType: mediaType, TMDBID: tmdbID, Title: title, Source: source}
			byKey[key] = entry
		}
		if activity.After(entry.Activity) {
			entry.Activity = activity
		}
		if entry.Title == "" {
			entry.Title = title
		}
		return entry
	}

	for _, item := range history {
		if !item.Watched {
			continue
		}
		mediaType, title, id, ids := personalizedHistoryIdentity(item)
		if entry := upsert(mediaType, extractTMDBID(mediaType, id, ids), title, firstNonZeroTime(item.WatchedAt, item.UpdatedAt), "watched"); entry != nil {
			entry.Source = "watched"
			entry.Episodes++
		}
	}
	watched := make(map[string]bool, len(byKey))
	for key := range byKey {
		watched[key] = true
	}

	progressWeight := make(map[string]float64)
	for _, item := range progress {
		mediaType, title, id, ids := personalizedProgressIdentity(item)
		tmdbID := extractTMDBID(mediaType, id, ids)
		if mediaType == "" || tmdbID <= 0 {
			continue
		}
		key := tasteKey(mediaType, tmdbID)
		if watched[key] {
			continue
		}
		var weight float64
		var source string
		switch {
		case item.HiddenFromContinueWatching && item.PercentWatched < 50:
			weight, source = tasteHiddenStartWeight, "hidden"
		case mediaType == "movie" && item.PercentWatched >= tasteAbandonMinPercent &&
			item.PercentWatched <= tasteAbandonMaxPercent && now.Sub(item.UpdatedAt) > tasteAbandonAfter:
			weight, source = tasteAbandonedWeight, "abandoned"
		case item.PercentWatched >= 20 && !item.HiddenFromContinueWatching:
			weight, source = tasteProgressWeight, "progress"
		default:
			continue
		}
		entry := upsert(mediaType, tmdbID, title, item.UpdatedAt, source)
		// Any positive progress on a series outweighs one hidden episode.
		if existing, ok := progressWeight[key]; !ok || weight > existing {
			progressWeight[key] = weight
			entry.Source = source
		}
	}

	for _, item := range watchlist {
		mediaType := normalizePersonalizedMediaType(item.MediaType)
		tmdbID := extractTMDBID(mediaType, item.ID, item.ExternalIDs)
		if mediaType == "" || tmdbID <= 0 {
			continue
		}
		key := tasteKey(mediaType, tmdbID)
		if _, ok := byKey[key]; ok {
			continue
		}
		upsert(mediaType, tmdbID, item.Name, item.AddedAt, "watchlist")
	}

	entries := make([]tasteEntry, 0, len(byKey))
	for key, entry := range byKey {
		decay := tasteDecay(entry.Activity, now)
		switch entry.Source {
		case "watched":
			boost := min(tasteMaxEpisodeBoost, 1+tasteEpisodeBoostFactor*float64(max(0, entry.Episodes-1)))
			entry.Weight = boost * decay
		case "watchlist":
			entry.Weight = tasteWatchlistWeight * max(decay, 0.5)
		default:
			entry.Weight = progressWeight[key] * decay
		}
		entries = append(entries, *entry)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := math.Abs(entries[i].Weight), math.Abs(entries[j].Weight)
		if a == b {
			return entries[i].Key < entries[j].Key
		}
		return a > b
	})
	return entries
}

// buildTasteProfile loads signals for the strongest entries (cached on disk
// by the metadata service) and aggregates them.
func buildTasteProfile(ctx context.Context, svc tasteSignalsService, entries []tasteEntry) *tasteProfile {
	profile := &tasteProfile{
		Entries:    entries,
		Signals:    make(map[string]metadatapkg.TasteSignals),
		Genres:     make(map[string]float64),
		GenreNames: make(map[string]string),
		Keywords:   make(map[int64]float64),
		People:     make(map[int64]*tastePerson),
	}
	if svc == nil {
		return profile
	}
	selected := entries[:min(len(entries), tasteMaxSignalTitles)]
	results := make([]metadatapkg.TasteSignals, len(selected))
	ok := make([]bool, len(selected))
	sem := make(chan struct{}, tasteSignalConcurrency)
	var wg sync.WaitGroup
	for i, entry := range selected {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			signals, err := svc.TasteSignals(ctx, entry.MediaType, entry.TMDBID)
			if err == nil {
				results[i], ok[i] = signals, true
			}
		}()
	}
	wg.Wait()

	for i, entry := range selected {
		if !ok[i] {
			continue
		}
		signals := results[i]
		profile.Signals[entry.Key] = signals
		for _, genre := range signals.Genres {
			key := entry.MediaType + ":" + strconv.FormatInt(genre.ID, 10)
			profile.Genres[key] += entry.Weight
			profile.GenreNames[key] = genre.Name
		}
		for _, keyword := range signals.KeywordIDs {
			profile.Keywords[keyword] += entry.Weight
		}
		if entry.Weight <= 0 || entry.Source == "watchlist" {
			continue
		}
		addPerson := func(ref metadatapkg.TasteRef, director bool, share float64) {
			person := profile.People[ref.ID]
			if person == nil {
				person = &tastePerson{ID: ref.ID, Name: ref.Name, Director: director, MediaType: entry.MediaType}
				profile.People[ref.ID] = person
			}
			person.Director = person.Director || director
			person.Weight += entry.Weight * share
			person.Titles++
		}
		for _, director := range signals.Directors {
			addPerson(director, true, 1)
		}
		for idx, member := range signals.Cast {
			addPerson(member, false, 1-float64(idx)*0.15)
		}
	}
	for _, weight := range profile.Genres {
		profile.maxGenre = max(profile.maxGenre, weight)
	}
	return profile
}

// genreAffinity scores genre IDs against the profile in [-1, 1].
func (p *tasteProfile) genreAffinity(mediaType string, genreIDs []int64) float64 {
	if p == nil || p.maxGenre <= 0 || len(genreIDs) == 0 {
		return 0
	}
	total := 0.0
	for _, id := range genreIDs {
		total += p.Genres[mediaType+":"+strconv.FormatInt(id, 10)]
	}
	return max(-1, min(1, total/float64(len(genreIDs))/p.maxGenre))
}

// topGenres returns the strongest positive genres for a media type.
func (p *tasteProfile) topGenres(mediaType string, limit int) []string {
	type pair struct {
		key    string
		weight float64
	}
	var pairs []pair
	for key, weight := range p.Genres {
		if weight > 0 && strings.HasPrefix(key, mediaType+":") {
			pairs = append(pairs, pair{key, weight})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].weight == pairs[j].weight {
			return pairs[i].key < pairs[j].key
		}
		return pairs[i].weight > pairs[j].weight
	})
	keys := make([]string, 0, limit)
	for _, pair := range pairs[:min(len(pairs), limit)] {
		keys = append(keys, pair.key)
	}
	return keys
}

// topPeople returns people seen in at least two titles, strongest first.
func (p *tasteProfile) topPeople(director bool, limit int) []*tastePerson {
	var people []*tastePerson
	for _, person := range p.People {
		if person.Director == director && person.Titles >= 2 {
			people = append(people, person)
		}
	}
	sort.Slice(people, func(i, j int) bool {
		if people[i].Weight == people[j].Weight {
			return people[i].ID < people[j].ID
		}
		return people[i].Weight > people[j].Weight
	})
	return people[:min(len(people), limit)]
}

// tasteProfileFor returns the cached profile for this history fingerprint,
// building it when missing.
func (h *MetadataHandler) tasteProfileFor(ctx context.Context, userID, fingerprint string, history []models.WatchHistoryItem, progress []models.PlaybackProgress, watchlist []models.WatchlistItem) *tasteProfile {
	key := userID + ":" + fingerprint
	h.tasteMu.Lock()
	if entry, ok := h.tasteCache[key]; ok && time.Now().Before(entry.expiresAt) {
		h.tasteMu.Unlock()
		return entry.profile
	}
	h.tasteMu.Unlock()

	svc, _ := h.serviceForUser(userID).(tasteSignalsService)
	profile := buildTasteProfile(ctx, svc, collectTasteEntries(history, progress, watchlist, time.Now().UTC()))
	if ctx.Err() != nil {
		return profile
	}
	h.tasteMu.Lock()
	if h.tasteCache == nil {
		h.tasteCache = make(map[string]tasteProfileCacheEntry)
	}
	now := time.Now()
	for cachedKey, cached := range h.tasteCache {
		if now.After(cached.expiresAt) {
			delete(h.tasteCache, cachedKey)
		}
	}
	h.tasteCache[key] = tasteProfileCacheEntry{profile: profile, expiresAt: now.Add(tasteProfileCacheTTL)}
	h.tasteMu.Unlock()
	return profile
}

func (h *MetadataHandler) listWatchlist(userID string) []models.WatchlistItem {
	if h.WatchlistService == nil {
		return nil
	}
	items, err := h.WatchlistService.List(userID)
	if err != nil {
		return nil
	}
	return items
}

// watchlistFingerprint keeps cache keys in step with watchlist edits.
func watchlistFingerprint(items []models.WatchlistItem) string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.MediaType+":"+item.ID)
	}
	sort.Strings(ids)
	return strconv.Itoa(len(ids)) + ":" + strconv.FormatUint(stableHash(strings.Join(ids, ",")), 16)
}

func stableHash(value string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(value))
	return h.Sum64()
}
