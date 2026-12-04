package handlers

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

func TestUnwrapPostedFileName(t *testing.T) {
	cases := map[string]string{
		`[1 9] - 'Octonauts.S01E05.The.Flying.Fish.AAC2.0.1080p.x265-PoF.par2'`: "Octonauts.S01E05.The.Flying.Fish.AAC2.0.1080p.x265-PoF",
		`[01/12] - "Show.S01E05.1080p.WEB-x265-GRP.mkv.vol03+04.par2"`:          "Show.S01E05.1080p.WEB-x265-GRP",
		`[3/40] - "Show.S01E05.1080p.WEB-x265-GRP.part02.rar"`:                  "Show.S01E05.1080p.WEB-x265-GRP",
		"Show.S01E05.1080p.WEB-x265-GRP":                                        "Show.S01E05.1080p.WEB-x265-GRP",
		`[1/2] - ".par2"`:                                                       `[1/2] - ".par2"`,
	}
	for in, want := range cases {
		if got := unwrapPostedFileName(in); got != want {
			t.Errorf("unwrapPostedFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFingerprintPostedSubjectUsesInnerGroup(t *testing.T) {
	fp := fingerprintRelease(`[1 9] - 'Octonauts.S01E05.The.Flying.Fish.AAC2.0.1080p.x265-PoF.par2'`)
	if fp.Group != "pof" {
		t.Fatalf("group = %q, want pof", fp.Group)
	}
	next := fingerprintRelease("Octonauts.S01E06.The.Whale.Shark.AAC2.0.1080p.x265-PoF")
	if tier := continuityTier(fp, next); tier < 1 {
		t.Fatalf("tier = %d, want a group match", tier)
	}
}

func TestReleaseLineDropsEpisodeAndName(t *testing.T) {
	a := fingerprintRelease("Octonauts - S01E07 - The Orcas - [x264-WEBDL-1080p AAC-2.0]")
	b := fingerprintRelease("Octonauts - S01E08 - The Great Algae Escape - [x264-WEBDL-1080p AAC-2.0]")
	c := fingerprintRelease("Octonauts - S01E08 - The Great Algae Escape - [x264-WEBDL-720p AAC-2.0]")
	if a.Group != "" || a.Line == "" {
		t.Fatalf("want group-less fingerprint with a line, got %+v", a)
	}
	if a.Line != b.Line {
		t.Fatalf("lines differ: %q vs %q", a.Line, b.Line)
	}
	if continuityTier(a, b) != 3 {
		t.Fatalf("same line tier = %d, want 3", continuityTier(a, b))
	}
	if continuityTier(a, c) != 0 {
		t.Fatalf("different quality tier = %d, want 0", continuityTier(a, c))
	}
}

func TestReleaseLineNeedsQualityPart(t *testing.T) {
	if line := releaseLine(normalizeReleaseTitle("Octonauts S01E07 The Orcas")); line != "" {
		t.Fatalf("line = %q, want none without a quality part", line)
	}
}

func TestSeasonPackExactMatchComesFirst(t *testing.T) {
	pack := "The Octonauts S01 Season 1 BBC CBeeBies UK HQ H264 WEB-DL 720p (50 Episodes)"
	prev := fingerprintRelease(pack)
	if !prev.valid() {
		t.Fatalf("season pack without group should be valid: %+v", prev)
	}
	results := []models.NZBResult{
		{Title: "The.Octonauts.S01E08.1080p.WEB-DL.H.264-UBWEB"},
		{Title: pack},
	}
	out, matched := preferSameReleaseOrder(results, prev)
	if matched != 1 || out[0].Title != pack {
		t.Fatalf("got matched=%d first=%q", matched, out[0].Title)
	}
}

func TestRecordSinceKeepsNewerHandPick(t *testing.T) {
	m := newReleaseContinuityMemory()
	warmupStarted := time.Now()
	time.Sleep(time.Millisecond)
	m.record("tv:1", "u1", "series", &models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.H.264-HAND"})
	_, stored, kept := m.recordSince("tv:1", "u1", "series", &models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.H.264-AUTO"}, warmupStarted)
	if stored || !kept {
		t.Fatalf("stored=%v kept=%v, want the hand pick kept", stored, kept)
	}
	fp, _ := m.lookup("tv:1", "u1", nil)
	if fp.Group != "hand" {
		t.Fatalf("group = %q, want hand", fp.Group)
	}
	// Work that started after the pick replaces it.
	if _, stored, _ := m.recordSince("tv:1", "u1", "series", &models.NZBResult{Title: "Show.S01E02.1080p.WEB-DL.H.264-AUTO"}, time.Now()); !stored {
		t.Fatal("newer prequeue pick should be stored")
	}
}

type fakeContinuityStore struct {
	mu      sync.Mutex
	rows    map[string]datastore.ReleaseContinuityRecord
	prunes  []int
	listErr error
}

func newFakeContinuityStore() *fakeContinuityStore {
	return &fakeContinuityStore{rows: map[string]datastore.ReleaseContinuityRecord{}}
}

func (f *fakeContinuityStore) Put(_ context.Context, rec datastore.ReleaseContinuityRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := releaseContinuityKey(rec.TitleID, rec.UserID)
	if cur, ok := f.rows[key]; ok && cur.RecordedAt.After(rec.RecordedAt) {
		return nil
	}
	f.rows[key] = rec
	return nil
}

func (f *fakeContinuityStore) ListRecent(_ context.Context, limit int) ([]datastore.ReleaseContinuityRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []datastore.ReleaseContinuityRecord
	for _, r := range f.rows {
		if len(out) >= limit {
			break
		}
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeContinuityStore) PruneOldest(_ context.Context, keep int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prunes = append(f.prunes, keep)
	return 0, nil
}

func syncMemory(store releaseContinuityStore) *releaseContinuityMemory {
	m := newReleaseContinuityMemory()
	m.persist = func(fn func()) { fn() }
	m.useStore(store)
	return m
}

func TestReleaseContinuitySurvivesRestartViaStore(t *testing.T) {
	store := newFakeContinuityStore()
	m := syncMemory(store)
	m.record("tv:1", "u1", "series", &models.NZBResult{Title: "Octonauts - S01E07 - The Orcas - [x264-WEBDL-1080p AAC-2.0]"})
	m.record("tmdb:movie:2", "u1", "movie", &models.NZBResult{Title: "Movie.2020.1080p.WEB-DL-GRP"})
	if len(store.rows) != 1 {
		t.Fatalf("stored %d rows, want only the series pick", len(store.rows))
	}

	restarted := syncMemory(store)
	fp, ok := restarted.lookup("tv:1", "u1", nil)
	if !ok || fp.Line == "" {
		t.Fatalf("lookup after restart = %+v, %v", fp, ok)
	}
	next := fingerprintRelease("Octonauts - S01E08 - The Great Algae Escape - [x264-WEBDL-1080p AAC-2.0]")
	if continuityTier(fp, next) != 3 {
		t.Fatal("restored pick should continue the title line")
	}
}

func TestReleaseContinuityStoreLoadErrorKeepsWorking(t *testing.T) {
	store := newFakeContinuityStore()
	store.listErr = errors.New("db down")
	m := syncMemory(store)
	m.record("tv:1", "u1", "series", &models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.H.264-GRP"})
	if _, ok := m.lookup("tv:1", "u1", nil); !ok {
		t.Fatal("memory should still work when loading fails")
	}
}

func TestReleaseContinuityPrunesOldest(t *testing.T) {
	store := newFakeContinuityStore()
	m := syncMemory(store)
	base := time.Now().Add(-time.Hour)
	m.mu.Lock()
	for i := 0; i < releaseContinuityMaxRecords; i++ {
		key := releaseContinuityKey("tv:"+time.Duration(i).String(), "u1")
		m.records[key] = releaseContinuityRecord{
			fingerprint: fingerprintRelease("Show.S01E01.1080p.WEB-DL.H.264-GRP"),
			recordedAt:  base.Add(time.Duration(i) * time.Millisecond),
		}
	}
	oldestKey := releaseContinuityKey("tv:"+time.Duration(0).String(), "u1")
	m.mu.Unlock()

	m.record("tv:new", "u1", "series", &models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.H.264-GRP"})
	m.mu.Lock()
	n := len(m.records)
	_, oldestLeft := m.records[oldestKey]
	m.mu.Unlock()
	if n != releaseContinuityMaxRecords || oldestLeft {
		t.Fatalf("records=%d oldestLeft=%v, want cap with oldest dropped", n, oldestLeft)
	}
	if len(store.prunes) != 1 || store.prunes[0] != releaseContinuityMaxRecords {
		t.Fatalf("store prunes = %v", store.prunes)
	}
}
