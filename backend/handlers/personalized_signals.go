package handlers

import (
	"sort"
	"strings"
	"time"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

// addWatchlistExclusion drops watchlisted titles from recommendations: the
// viewer already knows about them.
func addWatchlistExclusion(excluded map[string]struct{}, watchlist []models.WatchlistItem) {
	for _, item := range watchlist {
		mediaType := normalizePersonalizedMediaType(item.MediaType)
		for key := range identityExclusionKeys(mediaType, item.ID, item.Name, item.Year, item.ExternalIDs) {
			excluded[key] = struct{}{}
		}
	}
}

// appendWatchlistSeeds adds the most recently watchlisted titles as weaker
// seeds: they are intent, not proof of taste.
func appendWatchlistSeeds(seeds []personalizedSeed, watchlist []models.WatchlistItem, now time.Time, limit int) []personalizedSeed {
	cutoff := now.AddDate(0, 0, -personalizedWatchlistSeedDays)
	existing := make(map[string]bool, len(seeds))
	for _, seed := range seeds {
		existing[seed.Key] = true
	}
	recent := make([]models.WatchlistItem, 0, len(watchlist))
	for _, item := range watchlist {
		if item.AddedAt.After(cutoff) {
			recent = append(recent, item)
		}
	}
	sort.SliceStable(recent, func(i, j int) bool { return recent[i].AddedAt.After(recent[j].AddedAt) })
	added := 0
	for _, item := range recent {
		if len(seeds) >= limit || added >= personalizedWatchlistSeedLimit {
			break
		}
		mediaType := normalizePersonalizedMediaType(item.MediaType)
		tmdbID := extractTMDBID(mediaType, item.ID, item.ExternalIDs)
		if mediaType == "" || tmdbID <= 0 {
			continue
		}
		key := tasteKey(mediaType, tmdbID)
		if existing[key] {
			continue
		}
		existing[key] = true
		seeds = append(seeds, personalizedSeed{
			Key:       key,
			MediaType: mediaType,
			TMDBID:    tmdbID,
			Title:     item.Name,
			Activity:  item.AddedAt,
			Strength:  0.6,
			Source:    "watchlist",
		})
		added++
	}
	return seeds
}

// watchedLanguages returns the original languages that make up at least
// minShare of the profile's positive, signal-backed history.
func (p *tasteProfile) watchedLanguages(minShare float64) map[string]bool {
	if p == nil {
		return nil
	}
	weights := map[string]float64{}
	total := 0.0
	for _, entry := range p.Entries {
		signals, ok := p.Signals[entry.Key]
		if !ok || entry.Weight <= 0 || signals.Language == "" {
			continue
		}
		weights[strings.ToLower(signals.Language)] += entry.Weight
		total += entry.Weight
	}
	languages := map[string]bool{}
	for language, weight := range weights {
		if total > 0 && weight/total >= minShare {
			languages[language] = true
		}
	}
	return languages
}

func (p *tasteProfile) signalsFor(key string) (metadatapkg.TasteSignals, bool) {
	if p == nil {
		return metadatapkg.TasteSignals{}, false
	}
	signals, ok := p.Signals[key]
	return signals, ok
}

// negativeCandidateKeys are the titles TMDB recommends for movies the viewer
// abandoned or hid: more of the same is unlikely to land.
func (p *tasteProfile) negativeCandidateKeys() map[string]struct{} {
	keys := make(map[string]struct{})
	if p == nil {
		return keys
	}
	for _, entry := range p.Entries {
		if entry.Weight >= 0 {
			continue
		}
		signals, ok := p.Signals[entry.Key]
		if !ok {
			continue
		}
		for _, rec := range signals.Recommendations {
			for key := range titleExclusionKeys(rec.Title) {
				keys[key] = struct{}{}
			}
		}
	}
	return keys
}
