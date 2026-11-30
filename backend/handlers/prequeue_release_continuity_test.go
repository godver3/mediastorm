package handlers

import (
	"testing"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

func titles(rs []models.NZBResult) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Title
	}
	return out
}

func TestFingerprintReleaseStripsObfuscatedSuffix(t *testing.T) {
	a := fingerprintRelease("Big.Brother.US.S11E22.AMZN.WEB-DL.DDP2.0.H.264-BTW")
	b := fingerprintRelease("Big.Brother.US.S11E23.AMZN.WEB-DL.DDP2.0.H.264-BTW-Obfuscated")
	if !a.valid() || a.Group != "btw" || a.Group != b.Group {
		t.Fatalf("groups = %q / %q, want btw", a.Group, b.Group)
	}
	if fingerprintRelease("  ").valid() {
		t.Fatal("empty title should be invalid")
	}
}

func TestPreferSameReleaseOrderTiers(t *testing.T) {
	prev := fingerprintRelease("Show.S01E01.1080p.AMZN.WEB-DL.H.264-GRP")
	results := []models.NZBResult{
		{Title: "Show.S01E02.2160p.WEB-DL.H.265-OTHER"},
		{Title: "Show.S01E02.720p.HDTV.x264-GRP"},         // tier 1: group only
		{Title: "Show.S01E02.720p.AMZN.WEB-DL.H.264-GRP"}, // tier 2: group+source
		{Title: "Show.S01E02.1080p.WEBRip.x264-NOPE"},
		{Title: "Show.S01E02.1080p.AMZN.WEB-DL.H.264-GRP"}, // tier 3
	}
	got, matched := preferSameReleaseOrder(results, prev)
	if matched != 3 {
		t.Fatalf("matched = %d, want 3", matched)
	}
	want := []string{results[4].Title, results[2].Title, results[1].Title, results[0].Title, results[3].Title}
	for i, title := range titles(got) {
		if title != want[i] {
			t.Fatalf("order = %v, want %v", titles(got), want)
		}
	}
}

func TestPreferSameReleaseOrderNoMatchKeepsOrder(t *testing.T) {
	prev := fingerprintRelease("Show.S01E01.1080p.WEB-DL.H.264-GRP")
	results := []models.NZBResult{{Title: "Show.S01E02.1080p.WEB-DL-A"}, {Title: "Show.S01E02.720p.WEB-DL-B"}}
	got, matched := preferSameReleaseOrder(results, prev)
	if matched != 0 || got[0].Title != results[0].Title || got[1].Title != results[1].Title {
		t.Fatalf("unexpected reorder: %v (matched %d)", titles(got), matched)
	}
	if _, m := preferSameReleaseOrder(results, releaseFingerprint{}); m != 0 {
		t.Fatal("invalid fingerprint should not reorder")
	}
}

func TestReleaseContinuityMemoryRecordAndLookup(t *testing.T) {
	m := newReleaseContinuityMemory()
	m.record("movie:1", "u1", "movie", &models.NZBResult{Title: "Film.2020.1080p.WEB-DL-GRP"})
	if _, ok := m.lookup("movie:1", "u1", nil); ok {
		t.Fatal("movies must not be recorded")
	}
	m.record("tv:1", "u1", "series", &models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.H.264-GRP"})
	fp, ok := m.lookup("tv:1", "u1", nil)
	if !ok || fp.Group != "grp" {
		t.Fatalf("lookup = %+v, %v", fp, ok)
	}
	if _, ok := m.lookup("tv:1", "u2", nil); ok {
		t.Fatal("records must be per profile")
	}
}

func TestReleaseContinuityLookupFallsBackToStore(t *testing.T) {
	store := playback.NewPrequeueStore(30 * time.Minute)
	old, _ := store.Create("tv:1", "Show", "u1", "series", 0, &models.EpisodeReference{SeasonNumber: 1, EpisodeNumber: 1}, "test")
	store.Update(old.ID, func(e *playback.PrequeueEntry) {
		e.SelectedResult = &models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.H.264-OLD"}
		e.CreatedAt = time.Now().Add(-10 * time.Minute)
	})
	newer, _ := store.Create("tv:1", "Show", "u1", "series", 0, &models.EpisodeReference{SeasonNumber: 1, EpisodeNumber: 2}, "test")
	store.Update(newer.ID, func(e *playback.PrequeueEntry) {
		e.SelectedResult = &models.NZBResult{Title: "Show.S01E02.1080p.WEB-DL.H.264-NEW"}
	})
	fp, ok := newReleaseContinuityMemory().lookup("tv:1", "u1", store)
	if !ok || fp.Group != "new" {
		t.Fatalf("fallback = %+v, %v; want group new", fp, ok)
	}
}

func TestPreviousReleaseForDefaultsOff(t *testing.T) {
	h := &PrequeueHandler{releaseContinuity: newReleaseContinuityMemory()}
	h.releaseContinuity.record("tv:1", "u1", "series", &models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.H.264-GRP"})
	if h.previousReleaseFor("tv:1", "u1", "", "series").valid() {
		t.Fatal("continuity must be off when the setting is unset")
	}
}
