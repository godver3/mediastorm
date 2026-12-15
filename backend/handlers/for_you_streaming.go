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
// profile: titles charting on several services first, then by chart position
// and genre taste. Everyone sees the same charts; the order is personal.
const (
	forYouStreamingSourceID    = "streaming:all"
	forYouStreamingConcurrency = 4
	forYouStreamingListWeight  = 20.0
	forYouStreamingRankWeight  = 30.0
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
		title models.Title
		score float64
	}
	byKey := map[string]*scored{}
	for _, list := range lists {
		for idx, item := range list {
			canonical := personalizedCanonicalTitleKey(item.Title)
			if canonical == "" {
				continue
			}
			position := forYouStreamingRankWeight * (1 - float64(idx)/float64(max(len(list), 1)))
			if existing := byKey[canonical]; existing != nil {
				existing.score += forYouStreamingListWeight + position
				continue
			}
			mediaType := normalizePersonalizedMediaType(item.Title.MediaType)
			score := position + taste.genreAffinityByName(mediaType, item.Title.Genres)*personalizedTasteAffinityWeight
			byKey[canonical] = &scored{title: item.Title, score: score}
		}
	}
	ranked := make([]*scored, 0, len(byKey))
	for _, candidate := range byKey {
		ranked = append(ranked, candidate)
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score == ranked[j].score {
			return ranked[i].title.Name < ranked[j].title.Name
		}
		return ranked[i].score > ranked[j].score
	})
	items := make([]models.TrendingItem, 0, len(ranked))
	for _, candidate := range ranked {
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
