package handlers

import (
	"sync"
	"testing"
	"time"

	"novastream/models"
)

// warmingEpisodeCountProvider caches a series' total a little after it is warmed,
// as the metadata service's background lookup does.
type warmingEpisodeCountProvider struct {
	mu     sync.Mutex
	counts map[string]int
	totals map[string]int
	delay  time.Duration
}

func (p *warmingEpisodeCountProvider) GetCachedReleasedEpisodeCount(q models.SeriesDetailsQuery) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.counts[q.TitleID]
	return c, ok
}

func (p *warmingEpisodeCountProvider) GetCachedReleasedEpisodes(q models.SeriesDetailsQuery) ([]models.ReleasedEpisode, bool) {
	c, ok := p.GetCachedReleasedEpisodeCount(q)
	if !ok {
		return nil, false
	}
	return seasonOneEpisodes(c), true
}

func (p *warmingEpisodeCountProvider) WarmReleasedEpisodeCount(q models.SeriesDetailsQuery) {
	total, ok := p.totals[q.TitleID]
	if !ok {
		return
	}
	time.AfterFunc(p.delay, func() {
		p.mu.Lock()
		p.counts[q.TitleID] = total
		p.mu.Unlock()
	})
}

func withEpisodeCountWarmWait(t *testing.T, wait time.Duration) {
	t.Helper()
	prev := episodeCountWarmWait
	episodeCountWarmWait = wait
	t.Cleanup(func() { episodeCountWarmWait = prev })
}

func seriesItem(tvdb int64, name string) models.TrendingItem {
	return models.TrendingItem{Title: models.Title{ID: name, Name: name, MediaType: "series", TVDBID: tvdb}}
}

func TestEnrichTrendingItems_WaitsBrieflyForWarmedCounts(t *testing.T) {
	withEpisodeCountWarmWait(t, time.Second)
	provider := &warmingEpisodeCountProvider{
		counts: map[string]int{},
		totals: map[string]int{"tvdb:100": 8},
		delay:  30 * time.Millisecond,
	}
	items := []models.TrendingItem{seriesItem(100, "Phony")}
	enrichTrendingItems(items, buildWatchStateIndex(nil, nil, nil), provider, true)
	if got := items[0].Title.UnwatchedCount; got == nil || *got != 8 {
		t.Fatalf("unwatched count = %v, want 8 on the first load", got)
	}
}

func TestEnrichTrendingItems_GivesUpOnSlowCountsAfterTheWait(t *testing.T) {
	withEpisodeCountWarmWait(t, 60*time.Millisecond)
	provider := &warmingEpisodeCountProvider{
		counts: map[string]int{},
		totals: map[string]int{"tvdb:100": 8},
		delay:  time.Second,
	}
	items := []models.TrendingItem{seriesItem(100, "Slow")}
	start := time.Now()
	enrichTrendingItems(items, buildWatchStateIndex(nil, nil, nil), provider, true)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("waited %v, want about the 60ms cap", elapsed)
	}
	if got := items[0].Title.UnwatchedCount; got != nil {
		t.Fatalf("unwatched count = %v, want none until a later load", *got)
	}
}

func TestEnrichTrendingItems_DoesNotWaitWhenCountsNotAsked(t *testing.T) {
	withEpisodeCountWarmWait(t, time.Second)
	provider := &warmingEpisodeCountProvider{counts: map[string]int{}, totals: map[string]int{"tvdb:100": 8}}
	start := time.Now()
	enrichTrendingItems([]models.TrendingItem{seriesItem(100, "X")}, buildWatchStateIndex(nil, nil, nil), provider, false)
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("waited %v without includeUnwatchedCounts", elapsed)
	}
}
