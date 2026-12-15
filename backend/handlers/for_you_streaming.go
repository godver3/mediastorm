package handlers

import (
	"context"
	"sort"
	"strings"
	"sync"

	"novastream/models"
	metadatapkg "novastream/services/metadata"
)

// "Popular on Streaming" pools the per-service top lists behind the Streaming
// Services shelf (Netflix, Disney+, … via MDBList) and ranks them for the
// profile: chart position leads, genre taste nudges a title a place or two,
// and titles in rejected genres are dropped.
const (
	forYouStreamingSourceID    = "streaming:all"
	forYouStreamingConcurrency = 4
	// Chart rank leads: a title's best position on any service's chart is
	// worth up to forYouStreamingRankWeight. Taste moves a title at most a
	// place or two on a ten-title chart, a second chart adds a little, and
	// titles in genres the profile rejects are dropped.
	forYouStreamingRankWeight  = 100.0
	forYouStreamingTasteWeight = 15.0
	forYouStreamingListBonus   = 5.0
	forYouStreamingRejectBelow = -0.5
	// The service lists hold far more than their chart (around 200 rows);
	// only the head is the current top 10.
	forYouStreamingChartDepth = 10
)

// streamingListURLs returns the enabled services' list URLs from the
// server's Streaming Services shelf.
func (h *MetadataHandler) streamingListURLs() []string {
	if h.CfgManager == nil {
		return nil
	}
	cfg, err := h.CfgManager.Load()
	if err != nil {
		return nil
	}
	var urls []string
	seen := map[string]bool{}
	for _, shelf := range cfg.HomeShelves.Shelves {
		if shelf.ID != "streaming-services" {
			continue
		}
		for _, service := range shelf.StreamingServices {
			if !service.Enabled {
				continue
			}
			for _, list := range service.Lists {
				url := strings.TrimSpace(list.URL)
				if url != "" && !seen[url] {
					seen[url] = true
					urls = append(urls, url)
				}
			}
		}
	}
	return urls
}

func (h *MetadataHandler) popularOnStreamingItems(ctx context.Context, service metadataService, taste *tasteProfile) []models.TrendingItem {
	urls := h.streamingListURLs()
	lists := make([][]models.TrendingItem, len(urls))
	sem := make(chan struct{}, forYouStreamingConcurrency)
	var wg sync.WaitGroup
	for i, url := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			items, _, _, err := service.GetCustomList(ctx, url, metadatapkg.CustomListOptions{Lite: true, DeferArtwork: true})
			if err == nil {
				lists[i] = items
			}
		}()
	}
	wg.Wait()
	return rankStreamingCharts(lists, taste)
}

func rankStreamingCharts(lists [][]models.TrendingItem, taste *tasteProfile) []models.TrendingItem {
	type scored struct {
		title  models.Title
		best   float64
		charts int
	}
	byKey := map[string]*scored{}
	for _, list := range lists {
		for idx, item := range list[:min(len(list), forYouStreamingChartDepth)] {
			canonical := personalizedCanonicalTitleKey(item.Title)
			if canonical == "" {
				continue
			}
			position := forYouStreamingRankWeight * (1 - float64(idx)/forYouStreamingChartDepth)
			candidate := byKey[canonical]
			if candidate == nil {
				candidate = &scored{title: item.Title}
				byKey[canonical] = candidate
			}
			candidate.best = max(candidate.best, position)
			candidate.charts++
		}
	}
	type ranked struct {
		title models.Title
		score float64
	}
	out := make([]ranked, 0, len(byKey))
	for _, candidate := range byKey {
		affinity := taste.genreAffinityByName(normalizePersonalizedMediaType(candidate.title.MediaType), candidate.title.Genres)
		if affinity <= forYouStreamingRejectBelow {
			continue
		}
		score := candidate.best + affinity*forYouStreamingTasteWeight + float64(candidate.charts-1)*forYouStreamingListBonus
		out = append(out, ranked{title: candidate.title, score: score})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score == out[j].score {
			return out[i].title.Name < out[j].title.Name
		}
		return out[i].score > out[j].score
	})
	items := make([]models.TrendingItem, 0, len(out))
	for _, candidate := range out {
		items = append(items, models.TrendingItem{Title: candidate.title})
	}
	return items
}

// genreAffinityByName scores genre names (MDBList items carry names, not
// TMDB IDs) against the profile in [-1, 1].
func (p *tasteProfile) genreAffinityByName(mediaType string, names []string) float64 {
	if p == nil || p.maxGenre <= 0 || len(names) == 0 {
		return 0
	}
	byName := map[string]float64{}
	for key, name := range p.GenreNames {
		if strings.HasPrefix(key, mediaType+":") {
			byName[strings.ToLower(name)] = p.Genres[key]
		}
	}
	total, matched := 0.0, 0
	for _, name := range names {
		if weight, ok := byName[strings.ToLower(strings.TrimSpace(name))]; ok {
			total += weight
			matched++
		}
	}
	if matched == 0 {
		return 0
	}
	return max(-1, min(1, total/float64(matched)/p.maxGenre))
}
