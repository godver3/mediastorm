package recordings

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"novastream/models"
)

// The fake recording repository is the retention repository too.

func (r *fakeRecordingRepo) ApplyRuleKeep(_ context.Context, ruleID string, keep models.RecordingKeep) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for id, rec := range r.recordings {
		if rec.KeepGroup == ruleID && rec.Keep != keep {
			rec.Keep = keep
			r.recordings[id] = rec
			n++
		}
	}
	return n, nil
}

func (r *fakeRecordingRepo) SetProtected(_ context.Context, id string, protected bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec, ok := r.recordings[id]; ok {
		rec.Protected = protected
		r.recordings[id] = rec
	}
	return nil
}

func (r *fakeRecordingRepo) NotePlayback(_ context.Context, id, userID string, at time.Time, watched bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.recordings[id]
	if !ok || rec.UserID != userID {
		return false, nil
	}
	rec.LastPlayedAt = &at
	if watched && rec.WatchedAt == nil {
		rec.WatchedAt = &at
	}
	r.recordings[id] = rec
	return true, nil
}

func (r *fakeRecordingRepo) MarkWatched(_ context.Context, id string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec, ok := r.recordings[id]; ok && rec.WatchedAt == nil {
		rec.WatchedAt = &at
		r.recordings[id] = rec
	}
	return nil
}

func (r *fakeRecordingRepo) ClearWatched(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec, ok := r.recordings[id]; ok {
		rec.WatchedAt = nil
		r.recordings[id] = rec
	}
	return nil
}

func (r *fakeRecordingRepo) ListRetentionCandidates(context.Context) ([]models.Recording, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []models.Recording
	for _, rec := range r.recordings {
		if rec.OutputPath != "" {
			out = append(out, rec)
		}
	}
	return out, nil
}

// --- planner -----------------------------------------------------------------

var planNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// finished is a completed recording of group g that started daysAgo days
// before planNow and ran an hour.
func finished(id, group string, daysAgo float64, keep models.RecordingKeep) retentionItem {
	start := planNow.Add(-time.Duration(daysAgo * float64(24*time.Hour)))
	end := start.Add(time.Hour)
	return retentionItem{
		rec: models.Recording{ID: id, UserID: "p1", KeepGroup: group, Keep: keep, Status: models.RecordingStatusCompleted,
			StartAt: start, EndAt: end, ActualEndAt: &end, OutputPath: "/rec/" + id + ".ts", OutputSizeBytes: 100},
		size: 100,
	}
}

func latest(n int) models.RecordingKeep {
	return models.RecordingKeep{Mode: models.RecordingKeepLatest, N: n}
}
func days(n int) models.RecordingKeep {
	return models.RecordingKeep{Mode: models.RecordingKeepDays, N: n}
}

var (
	keepDefault = models.RecordingKeep{Mode: models.RecordingKeepDefault}
	keepAll     = models.RecordingKeep{Mode: models.RecordingKeepAll}
	keepWatched = models.RecordingKeep{Mode: models.RecordingKeepWatched}
	keepSpace   = models.RecordingKeep{Mode: models.RecordingKeepSpace}
)

func decided(decisions []retentionDecision) []string {
	out := make([]string, 0, len(decisions))
	for _, d := range decisions {
		out = append(out, d.rec.ID)
	}
	return out
}

func with(it retentionItem, change func(*models.Recording)) retentionItem {
	change(&it.rec)
	return it
}

func TestPlanRetention(t *testing.T) {
	watchedAt := func(ago time.Duration) func(*models.Recording) {
		return func(r *models.Recording) { at := planNow.Add(-ago); r.WatchedAt = &at }
	}
	cases := []struct {
		name      string
		in        retentionInput
		want      []string
		shortfall int64
	}{
		{
			name: "keep all is never deleted, nor for space",
			in: retentionInput{items: []retentionItem{finished("a", "r", 900, keepAll), finished("b", "", 900, models.RecordingKeep{})},
				maxBytes: 1, minFreeBytes: 1 << 40, freeKnown: true},
			want: nil, shortfall: 1 << 40,
		},
		{
			name: "latest N keeps the newest completed",
			in: retentionInput{items: []retentionItem{
				finished("d1", "r", 1, latest(2)), finished("d2", "r", 2, latest(2)), finished("d3", "r", 3, latest(2)), finished("d4", "r", 4, latest(2)),
				finished("other", "s", 9, latest(2)),
			}},
			want: []string{"d4", "d3"},
		},
		{
			name: "partials do not count and go once older than the Nth kept",
			in: retentionInput{items: []retentionItem{
				finished("d1", "r", 1, latest(2)),
				with(finished("p-new", "r", 0.5, latest(2)), func(r *models.Recording) { r.Status = models.RecordingStatusFailed }),
				finished("d3", "r", 3, latest(2)),
				with(finished("p-mid", "r", 2, latest(2)), func(r *models.Recording) { r.Status = models.RecordingStatusCancelled }),
				with(finished("p-old", "r", 4, latest(2)), func(r *models.Recording) { r.Status = models.RecordingStatusFailed }),
			}},
			// Two completed recordings are kept (d1, d3); p-mid is newer than d3.
			want: []string{"p-old"},
		},
		{
			name: "partials stay while fewer than N completed",
			in: retentionInput{items: []retentionItem{
				finished("d1", "r", 1, latest(3)),
				with(finished("p", "r", 9, latest(3)), func(r *models.Recording) { r.Status = models.RecordingStatusFailed }),
			}},
			want: nil,
		},
		{
			name: "a partial without anything recorded is not touched",
			in: retentionInput{items: []retentionItem{
				finished("d1", "r", 1, latest(1)),
				with(retentionItem{rec: finished("p", "r", 9, latest(1)).rec}, func(r *models.Recording) {
					r.Status, r.OutputSizeBytes = models.RecordingStatusFailed, 0
				}),
			}},
			want: nil,
		},
		{
			name: "protected recordings stay and do not count",
			in: retentionInput{items: []retentionItem{
				with(finished("d1", "r", 1, latest(1)), func(r *models.Recording) { r.Protected = true }),
				finished("d2", "r", 2, latest(1)), finished("d3", "r", 3, latest(1)),
			}},
			want: []string{"d3"},
		},
		{
			name: "the keep group outlives the rule",
			in: retentionInput{items: []retentionItem{
				with(finished("d1", "deleted-rule", 1, latest(1)), func(r *models.Recording) { r.RuleID = "" }),
				with(finished("d2", "deleted-rule", 2, latest(1)), func(r *models.Recording) { r.RuleID = "" }),
			}},
			want: []string{"d2"},
		},
		{
			name: "days: older than N days after its end",
			in: retentionInput{items: []retentionItem{
				finished("young", "r", 7, days(7)), // ended an hour less than 7 days ago
				finished("old", "r", 7.05, days(7)),
			}},
			want: []string{"old"},
		},
		{
			name: "watched: a day after it was last played",
			in: retentionInput{items: []retentionItem{
				with(finished("fresh", "r", 3, keepWatched), watchedAt(20*time.Hour)),
				with(finished("done", "r", 3, keepWatched), watchedAt(25*time.Hour)),
				with(with(finished("replayed", "r", 3, keepWatched), watchedAt(48*time.Hour)), func(r *models.Recording) {
					at := planNow.Add(-5 * time.Hour)
					r.LastPlayedAt = &at
				}),
				finished("unwatched", "r", 30, keepWatched),
			}},
			want: []string{"done"},
		},
		{
			name: "unfinished, active, unsettled and recently played recordings stay",
			in: retentionInput{items: []retentionItem{
				finished("d1", "r", 1, latest(1)),
				with(finished("running", "r", 2, latest(1)), func(r *models.Recording) { r.Status = models.RecordingStatusRunning }),
				with(finished("pending", "r", 3, latest(1)), func(r *models.Recording) { r.Status = models.RecordingStatusPending }),
				{rec: finished("active", "r", 4, latest(1)).rec, size: 100, active: true},
				with(finished("played", "r", 5, latest(1)), func(r *models.Recording) {
					at := planNow.Add(-3 * time.Hour)
					r.LastPlayedAt = &at
				}),
				with(finished("padded", "r", 6, latest(1)), func(r *models.Recording) {
					r.EndAt = planNow.Add(-5 * time.Minute)
					r.ActualEndAt = nil
				}),
				with(finished("no-file", "r", 7, latest(1)), func(r *models.Recording) { r.OutputPath = "" }),
				finished("gone", "r", 8, latest(1)),
			}},
			want: []string{"gone"},
		},
		{
			name: "space: watched first, then the oldest, until enough is free",
			in: retentionInput{
				items: []retentionItem{
					finished("s-new", "r", 1, keepSpace), finished("s-old", "r", 5, keepSpace), finished("s-mid", "r", 3, keepSpace),
					with(finished("w-new", "w", 0.5, keepWatched), watchedAt(2*time.Hour)),
					finished("w-unwatched", "w", 9, keepWatched),
					finished("all", "a", 20, keepAll),
				},
				maxBytes: 450, // 600 used
			},
			want: []string{"w-new", "s-old"},
		},
		{
			name: "space counts expired recordings first",
			in: retentionInput{
				items:    []retentionItem{finished("d1", "r", 1, latest(1)), finished("d2", "r", 2, latest(1)), finished("s", "s", 3, keepSpace)},
				maxBytes: 200,
			},
			want: []string{"d2"},
		},
		{
			name: "space respects the other keeps and reports the shortfall",
			in: retentionInput{
				items: []retentionItem{
					finished("s", "s", 2, keepSpace), finished("l1", "l", 1, latest(5)), finished("d", "d", 1, days(30)),
					with(finished("p", "s", 9, keepSpace), func(r *models.Recording) { r.Protected = true }),
				},
				freeKnown: true, freeBytes: 100, minFreeBytes: 400,
			},
			want: []string{"s"}, shortfall: 200,
		},
		{
			name: "unknown free space ignores the free space limit",
			in: retentionInput{
				items:        []retentionItem{finished("s", "s", 2, keepSpace)},
				minFreeBytes: 1 << 40,
			},
			want: nil,
		},
		{
			name: "one pass deletes at most maxDeletions, the oldest first",
			in: retentionInput{
				items: []retentionItem{
					finished("d1", "r", 1, latest(1)), finished("d2", "r", 2, latest(1)), finished("d3", "r", 3, latest(1)), finished("d4", "r", 4, latest(1)),
				},
				maxDeletions: 2,
			},
			want: []string{"d4", "d3"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.now = planNow
			decisions, shortfall := planRetention(tc.in)
			got := decided(decisions)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("deleted %v, want %v", got, tc.want)
			}
			if shortfall != tc.shortfall {
				t.Fatalf("shortfall %d, want %d", shortfall, tc.shortfall)
			}
		})
	}
}

func TestPlanRetentionMissingFileCountsNoSpace(t *testing.T) {
	missing := finished("missing", "s", 9, keepSpace)
	missing.size = 0
	decisions, shortfall := planRetention(retentionInput{now: planNow, items: []retentionItem{missing, finished("s", "s", 1, keepSpace)}, maxBytes: 50})
	if got := decided(decisions); len(got) != 1 || got[0] != "s" || shortfall != 0 {
		t.Fatalf("deleted %v (shortfall %d): a missing file frees nothing", got, shortfall)
	}
}

func TestNormalizeKeep(t *testing.T) {
	cases := []struct {
		in      models.RecordingKeep
		want    models.RecordingKeep
		wantErr bool
	}{
		{in: models.RecordingKeep{}, want: keepDefault},
		{in: models.RecordingKeep{Mode: " Default ", N: 3}, want: keepDefault},
		{in: models.RecordingKeep{Mode: "ALL", N: 4}, want: keepAll},
		{in: models.RecordingKeep{Mode: "watched", N: 3}, want: keepWatched},
		{in: models.RecordingKeep{Mode: " space "}, want: keepSpace},
		{in: latest(5), want: latest(5)},
		{in: days(1000), want: days(1000)},
		{in: latest(0), wantErr: true},
		{in: days(1001), wantErr: true},
		{in: latest(-1), wantErr: true},
		{in: models.RecordingKeep{Mode: "forever"}, wantErr: true},
	}
	for _, tc := range cases {
		got, err := NormalizeKeep(tc.in)
		if tc.wantErr {
			if !errors.Is(err, ErrInvalidKeep) {
				t.Errorf("NormalizeKeep(%+v) err = %v, want ErrInvalidKeep", tc.in, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizeKeep(%+v) = %+v, %v; want %+v", tc.in, got, err, tc.want)
		}
	}
}

func TestRecordingIDFromItemID(t *testing.T) {
	cases := map[string]string{
		"recording:3f2a-11/recording.ts":                               "3f2a-11",
		"RECORDING:abc/Show - 2026.ts":                                 "abc",
		"http://host:7777/api/live/recordings/abc-1/stream?token=x":    "abc-1",
		"/api/live/recordings/abc-2":                                   "abc-2",
		"/live/recordings/abc-3?x=1":                                   "abc-3",
		"tmdb:movie:1":                                                 "",
		"recording:":                                                   "",
		"recording:../etc/passwd":                                      "",
		"/api/live/recordings/":                                        "",
		"recording:" + strings.Repeat("a", 65) + "/x.ts":               "",
		"https://example.invalid/api/live/recordings/a%20b/stream?x=1": "",
	}
	for in, want := range cases {
		got, ok := RecordingIDFromItemID(in)
		if got != want || ok != (want != "") {
			t.Errorf("RecordingIDFromItemID(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestDiskFree(t *testing.T) {
	free, ok := diskFree(t.TempDir())
	switch runtime.GOOS {
	case "linux", "windows":
		if !ok || free <= 0 {
			t.Fatalf("diskFree = %d, %v; want the free space", free, ok)
		}
	default:
		if ok {
			t.Fatalf("diskFree known on %s", runtime.GOOS)
		}
	}
	if _, ok := diskFree(filepath.Join(t.TempDir(), "missing", "dir")); ok {
		t.Fatal("diskFree of a missing directory must be unknown")
	}
}

// --- service -----------------------------------------------------------------

// retentionService has recordings with files under a temporary recordings
// directory, as the recorder writes them.
func retentionService(t *testing.T, recs ...models.Recording) (*Service, *fakeRecordingRepo, string) {
	t.Helper()
	dir := t.TempDir()
	for i := range recs {
		if recs[i].OutputPath == "" {
			recs[i].OutputPath = filepath.Join(dir, recs[i].UserID, recs[i].ID+".ts")
		}
		if strings.HasPrefix(recs[i].OutputPath, dir) {
			if err := os.MkdirAll(filepath.Dir(recs[i].OutputPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(recs[i].OutputPath, []byte("0123456789"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(EDLPath(recs[i].OutputPath), []byte("1\t2\t0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	repo := newFakeRecordingRepo(recs...)
	svc := newTestService(repo, "", dir)
	svc.retentionWake = make(chan struct{}, 1)
	svc.SetRetentionRepository(repo)
	return svc, repo, dir
}

func oldRecording(id, group string, daysAgo int, keep models.RecordingKeep) models.Recording {
	rec := finished(id, group, float64(daysAgo), keep).rec
	rec.OutputPath = ""
	now := time.Now().UTC()
	rec.StartAt = now.Add(-time.Duration(daysAgo) * 24 * time.Hour)
	rec.EndAt = rec.StartAt.Add(time.Hour)
	end := rec.EndAt
	rec.ActualEndAt = &end
	return rec
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestRetentionPassDeletesFileEDLAndRow(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("new", "r", 1, latest(1)), oldRecording("old", "r", 2, latest(1)))
	old, _ := repo.Get(context.Background(), "old")
	deleted, freed := svc.retentionPass(context.Background(), time.Now().UTC())
	if deleted != 1 || freed != 10 {
		t.Fatalf("deleted %d, freed %d; want 1, 10", deleted, freed)
	}
	if exists(old.OutputPath) || exists(EDLPath(old.OutputPath)) {
		t.Fatal("file or commercial breaks left behind")
	}
	if rec, _ := repo.Get(context.Background(), "old"); rec != nil {
		t.Fatal("row left behind")
	}
	if rec, _ := repo.Get(context.Background(), "new"); rec == nil || !exists(rec.OutputPath) {
		t.Fatal("the newest recording was deleted")
	}
}

func TestRetentionPassWithoutKeepOrLimitsDeletesNothing(t *testing.T) {
	recs := []models.Recording{oldRecording("a", "r", 400, models.RecordingKeep{}), oldRecording("b", "", 400, keepAll)}
	svc, repo, _ := retentionService(t, recs...)
	svc.SetStorageLimits(func() StorageLimits { return StorageLimits{} })
	if deleted, _ := svc.retentionPass(context.Background(), time.Now().UTC()); deleted != 0 {
		t.Fatalf("deleted %d recordings by default", deleted)
	}
	if n, _ := repo.Count(context.Background()); n != 2 {
		t.Fatalf("%d recordings left", n)
	}
}

func TestRetentionRefusesPathOutsideRecordings(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "elsewhere.ts")
	if err := os.WriteFile(outside, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	escaped := oldRecording("escaped", "r", 3, latest(1))
	svc, repo, dir := retentionService(t, oldRecording("new", "r", 1, latest(1)))
	escaped.OutputPath = outside
	repo.recordings["escaped"] = escaped
	if deleted, _ := svc.retentionPass(context.Background(), time.Now().UTC()); deleted != 0 {
		t.Fatalf("deleted %d", deleted)
	}
	if !exists(outside) {
		t.Fatal("a file outside the recordings directory was deleted")
	}
	if rec, _ := repo.Get(context.Background(), "escaped"); rec == nil {
		t.Fatal("the row of a refused deletion was removed")
	}
	// Relative escapes are refused too.
	for _, p := range []string{filepath.Join(dir, "..", "x.ts"), dir, filepath.Join(dir, "p1", "..", "..", "x.ts")} {
		if _, err := svc.sandboxedRecordingPath(p); !errors.Is(err, errOutsideRecordings) {
			t.Errorf("sandboxedRecordingPath(%q) err = %v", p, err)
		}
	}
}

func TestRetentionRefusesSymlinkedEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	svc, _, dir := retentionService(t)
	outsideDir := t.TempDir()
	target := filepath.Join(outsideDir, "victim.ts")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(dir, "p1")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.sandboxedRecordingPath(filepath.Join(dir, "p1", "victim.ts")); !errors.Is(err, errOutsideRecordings) {
		t.Fatalf("symlinked directory: err = %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link.ts")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.sandboxedRecordingPath(filepath.Join(dir, "link.ts")); err == nil {
		t.Fatal("a symlink must not be deleted")
	}
}

func TestRetentionRechecksUnderTheRowLock(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("new", "r", 1, latest(1)), oldRecording("old", "r", 2, latest(1)))
	planned, _ := repo.Get(context.Background(), "old")
	changes := map[string]func(){
		"protected": func() { _ = svc.SetProtected("old", true) },
		"played": func() {
			_ = svc.notePlayback("p1", "old", time.Now().UTC(), 0, 0)
		},
		"keep": func() { _, _ = repo.ApplyRuleKeep(context.Background(), "r", keepAll) },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			repo.recordings["old"] = *planned
			change()
			if err := deletePlanned(svc, *planned); !errors.Is(err, errRetentionChanged) {
				t.Fatalf("err = %v, want errRetentionChanged", err)
			}
			if !exists(planned.OutputPath) {
				t.Fatal("deleted after it changed")
			}
		})
	}
	repo.recordings["old"] = *planned
	svc.active["old"] = func() {}
	if err := deletePlanned(svc, *planned); !errors.Is(err, errRetentionChanged) {
		t.Fatalf("active recording: err = %v", err)
	}
}

func TestRetentionMissingFileStillDeletesRow(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("new", "r", 1, latest(1)), oldRecording("old", "r", 2, latest(1)))
	old, _ := repo.Get(context.Background(), "old")
	if err := os.Remove(old.OutputPath); err != nil {
		t.Fatal(err)
	}
	if err := deletePlanned(svc, *old); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "old"); rec != nil || exists(EDLPath(old.OutputPath)) {
		t.Fatal("row or commercial breaks of a missing file left behind")
	}
}

func TestRetentionKeepsRowWhenRemovalFails(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("new", "r", 1, latest(1)), oldRecording("old", "r", 2, latest(1)))
	old, _ := repo.Get(context.Background(), "old")
	// Its commercial breaks cannot be removed: a directory with a file in it.
	edl := EDLPath(old.OutputPath)
	_ = os.Remove(edl)
	if err := os.MkdirAll(filepath.Join(edl, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := deletePlanned(svc, *old); err == nil {
		t.Fatal("removal failed but reported success")
	}
	if rec, _ := repo.Get(context.Background(), "old"); rec == nil {
		t.Fatal("row removed although its files could not be")
	}
	if !exists(old.OutputPath) {
		t.Fatal("the recording file went although the deletion failed")
	}
}

func TestRetentionSpaceLimitDeletesSpaceRecordings(t *testing.T) {
	svc, repo, _ := retentionService(t,
		oldRecording("s-old", "s", 3, keepSpace), oldRecording("s-new", "s", 1, keepSpace), oldRecording("kept", "k", 5, keepAll))
	svc.SetStorageLimits(func() StorageLimits { return StorageLimits{MaxBytes: 15} })
	if deleted, _ := svc.retentionPass(context.Background(), time.Now().UTC()); deleted != 2 {
		t.Fatalf("deleted %d, want 2 (only the space recordings, 30 bytes over 15)", deleted)
	}
	if rec, _ := repo.Get(context.Background(), "kept"); rec == nil {
		t.Fatal("a keep-all recording was deleted for space")
	}
}

func TestRetentionPassesDoNotOverlap(t *testing.T) {
	svc, _, _ := retentionService(t, oldRecording("new", "r", 1, latest(1)), oldRecording("old", "r", 2, latest(1)))
	svc.retentionMu.Lock()
	deleted, _ := svc.retentionPass(context.Background(), time.Now().UTC())
	svc.retentionMu.Unlock()
	if deleted != 0 {
		t.Fatal("a pass ran while another held the lock")
	}
}

func TestFinalizationWakesRetention(t *testing.T) {
	svc, repo, _ := retentionService(t)
	rec := oldRecording("r1", "r", 1, latest(1))
	rec.OutputPath = filepath.Join(svc.outputDir, "r1.ts")
	repo.recordings["r1"] = rec
	svc.finalizeFailure(rec, time.Now().UTC(), "source ended")
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("a failed recording with a file did not wake retention")
	}
	svc.finalizeCancelledRecording(&rec)
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("a cancelled recording did not wake retention")
	}
}

func TestUpdateRuleAppliesKeepAndWakes(t *testing.T) {
	rules := &fakeRuleRepo{rules: map[string]models.RecordingRule{"r": {ID: "r", UserID: "p1", MatchType: models.RecordingRuleMatchTitle, Pattern: "x", Enabled: true}}}
	svc, repo, _ := retentionService(t, oldRecording("a", "r", 1, keepAll), oldRecording("b", "other", 1, keepAll))
	svc.rules = rules
	svc.ruleWake = make(chan struct{}, 1)
	updated, err := svc.UpdateRule("r", models.UpdateRecordingRuleRequest{Keep: &models.RecordingKeep{Mode: "latest", N: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Keep != latest(3) || rules.rules["r"].Keep != latest(3) {
		t.Fatalf("rule keep = %+v", updated.Keep)
	}
	if a, _ := repo.Get(context.Background(), "a"); a.Keep != latest(3) {
		t.Fatalf("the rule's recording keeps %+v", a.Keep)
	}
	if b, _ := repo.Get(context.Background(), "b"); b.Keep != keepAll {
		t.Fatalf("another rule's recording changed to %+v", b.Keep)
	}
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("a keep change did not wake retention")
	}
	if _, err := svc.UpdateRule("r", models.UpdateRecordingRuleRequest{Keep: &models.RecordingKeep{Mode: "days"}}); !errors.Is(err, ErrInvalidKeep) {
		t.Fatalf("invalid keep: %v", err)
	}
	// The same keep again changes nothing and wakes nothing.
	if _, err := svc.UpdateRule("r", models.UpdateRecordingRuleRequest{Keep: &models.RecordingKeep{Mode: "latest", N: 3}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-svc.retentionWake:
		t.Fatal("an unchanged keep woke retention")
	default:
	}
}

func TestCreateRuleNormalizesKeep(t *testing.T) {
	repo := &fakeRuleRepo{rules: map[string]models.RecordingRule{}}
	svc := &Service{rules: repo, ruleWake: make(chan struct{}, 1)}
	base := models.RecordingRule{UserID: "p1", MatchType: models.RecordingRuleMatchTitle, Pattern: "News", ChannelID: "c1", TvgID: "news.1"}
	rule, err := svc.CreateRule(base)
	if err != nil || rule.Keep != keepDefault {
		t.Fatalf("default keep = %+v, %v", rule.Keep, err)
	}
	bad := base
	bad.Pattern, bad.Keep = "Other", models.RecordingKeep{Mode: "latest", N: 2000}
	if _, err := svc.CreateRule(bad); !errors.Is(err, ErrInvalidKeep) {
		t.Fatalf("invalid keep: %v", err)
	}
}

func TestExpandedAiringsCopyRuleKeep(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	ch := Channel{ID: "c1", TvgID: "one", Name: "One", SourceURL: "http://tv.example/1"}
	rules := &scheduleRuleRepo{all: []models.RecordingRule{{ID: "rule-1", UserID: "p1", MatchType: models.RecordingRuleMatchTitle,
		Pattern: "News", ChannelID: "c1", Enabled: true, Keep: latest(4)}}}
	s := &Service{repo: newFakeRecordingRepo(), rules: rules,
		epg: airingSchedule{"one": {{Title: "News", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)}}}}
	s.channels = fixedChannels{ch}
	s.expandEnabledRules()
	if len(rules.created) != 1 {
		t.Fatalf("scheduled %d airings", len(rules.created))
	}
	if got := rules.created[0]; got.Keep != latest(4) || got.KeepGroup != "rule-1" {
		t.Fatalf("scheduled airing keep = %+v group %q", got.Keep, got.KeepGroup)
	}
}

func TestSingleRecordingsKeepAll(t *testing.T) {
	repo := newFakeRecordingRepo()
	svc := newTestService(repo, "", t.TempDir())
	start := time.Now().UTC().Add(time.Hour)
	rec, err := svc.CreateTimeBlock(models.CreateTimeBlockRecordingRequest{ProfileID: "p1", ChannelID: "c1", ChannelName: "One",
		SourceURL: "http://tv.example/1", Start: start.Format(time.RFC3339), Stop: start.Add(time.Hour).Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Keep != keepAll || rec.KeepGroup != "" {
		t.Fatalf("single recording keep = %+v group %q", rec.Keep, rec.KeepGroup)
	}
}

func TestNotePlaybackOwnerOnlyAndThrottled(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("r1", "r", 1, keepWatched))
	now := time.Now().UTC()
	if err := svc.notePlayback("someone-else", "r1", now, 0, 100); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); rec.LastPlayedAt != nil || rec.WatchedAt != nil {
		t.Fatal("another profile's playback was noted")
	}
	if err := svc.notePlayback("p1", "r1", now, 0, 0); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); rec.LastPlayedAt == nil || rec.WatchedAt != nil {
		t.Fatalf("owner's playback: last played %v watched %v", rec.LastPlayedAt, rec.WatchedAt)
	}

	if !svc.shouldNotePlayback("p1", "r1", now, false) {
		t.Fatal("first report not noted")
	}
	if svc.shouldNotePlayback("p1", "r1", now.Add(time.Minute), false) {
		t.Fatal("a report a minute later was noted again")
	}
	if !svc.shouldNotePlayback("p1", "r1", now.Add(2*time.Minute), true) {
		t.Fatal("reaching the end must be noted at once")
	}
	if svc.shouldNotePlayback("p1", "r1", now.Add(3*time.Minute), true) {
		t.Fatal("watched again within the interval was noted")
	}
	if !svc.shouldNotePlayback("p1", "r1", now.Add(8*time.Minute), false) {
		t.Fatal("a report after the interval was not noted")
	}
	if !svc.shouldNotePlayback("p2", "r1", now.Add(8*time.Minute), false) {
		t.Fatal("throttled across profiles")
	}

	// The public entry point writes in the background.
	svc.playNotes = nil
	svc.NotePlayback("p1", "recording:r1/r1.ts", 0, 95)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if rec, _ := repo.Get(context.Background(), "r1"); rec.WatchedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("playing to 95 % did not mark the recording watched")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSetProtectedAndWatched(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("r1", "r", 1, keepSpace))
	if err := svc.SetProtected("r1", true); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); !rec.Protected {
		t.Fatal("not protected")
	}
	if err := svc.SetProtected("r1", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("unprotecting did not wake retention")
	}
	if err := svc.SetProtected("missing", true); !errors.Is(err, ErrRecordingNotFound) {
		t.Fatalf("missing recording: %v", err)
	}
	if err := svc.SetWatched("p2", "r1", true); !errors.Is(err, ErrRecordingNotFound) {
		t.Fatalf("another profile marked it watched: %v", err)
	}
	if err := svc.SetWatched("p1", "r1", true); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); rec.WatchedAt == nil {
		t.Fatal("not watched")
	}
	if err := svc.SetWatched("", "r1", false); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); rec.WatchedAt != nil {
		t.Fatal("still watched")
	}
	plain := newTestService(newFakeRecordingRepo(), "", t.TempDir())
	if err := plain.SetProtected("r1", true); !errors.Is(err, ErrRetentionUnavailable) {
		t.Fatalf("without retention: %v", err)
	}
}

func TestStorageUsage(t *testing.T) {
	a, b := oldRecording("a", "r", 1, keepAll), oldRecording("b", "r", 2, keepAll)
	b.UserID = "p2"
	svc, _, _ := retentionService(t, a, b)
	svc.SetStorageLimits(func() StorageLimits { return StorageLimits{MaxBytes: 1000, MinFreeBytes: -5} })
	svc.diskFree = func(string) (int64, bool) { return 4242, true }
	usage, err := svc.StorageUsage("p2")
	if err != nil {
		t.Fatal(err)
	}
	want := models.RecordingStorage{UsedBytes: 20, ProfileUsedBytes: 10, FreeBytes: 4242, FreeKnown: true, MaxBytes: 1000, DefaultKeep: keepAll}
	if usage != want {
		t.Fatalf("usage = %+v, want %+v", usage, want)
	}
	svc.SetDefaultKeep(func() models.RecordingKeep { return days(9) })
	if usage, _ := svc.StorageUsage(""); usage.DefaultKeep != days(9) {
		t.Fatalf("default keep = %+v", usage.DefaultKeep)
	}
}

// --- review fixes ------------------------------------------------------------

// Free space that does not follow the deletions (snapshots, open files,
// late-freeing volumes, other data) must not make every pass delete more.
func TestRetentionFreeSpaceLimitWaitsForFreeSpace(t *testing.T) {
	var recs []models.Recording
	for i := 1; i <= 6; i++ {
		recs = append(recs, oldRecording("s"+strconv.Itoa(i), "s", 10-i, keepSpace))
	}
	svc, repo, _ := retentionService(t, recs...)
	svc.SetStorageLimits(func() StorageLimits { return StorageLimits{MinFreeBytes: 100} })
	free := int64(80)
	svc.diskFree = func(string) (int64, bool) { return free, true }
	now := time.Now().UTC()
	// 20 bytes short: two 10-byte recordings go, the oldest first.
	if deleted, freed := svc.retentionPass(context.Background(), now); deleted != 2 || freed != 20 {
		t.Fatalf("first pass deleted %d (%d bytes), want 2 (20)", deleted, freed)
	}
	if rec, _ := repo.Get(context.Background(), "s1"); rec != nil {
		t.Fatal("not the oldest went first")
	}
	// Free space stays where it was: later passes delete nothing more.
	for pass := 2; pass <= 6; pass++ {
		if deleted, _ := svc.retentionPass(context.Background(), now.Add(time.Duration(pass)*10*time.Minute)); deleted != 0 {
			t.Fatalf("pass %d deleted %d although free space did not follow", pass, deleted)
		}
	}
	if usage, _ := svc.StorageUsage(""); !usage.FreeSpaceStuck {
		t.Fatalf("usage does not say free space is stuck: %+v", usage)
	}
	if n, _ := repo.Count(context.Background()); n != 4 {
		t.Fatalf("%d recordings left, want 4", n)
	}
	// It rises by half of what went (10 of 20): the next pass carries on.
	free = 90
	if deleted, _ := svc.retentionPass(context.Background(), now.Add(time.Hour)); deleted != 1 {
		t.Fatalf("after free space rose: deleted %d, want 1", deleted)
	}
	if usage, _ := svc.StorageUsage(""); usage.FreeSpaceStuck {
		t.Fatal("still reported stuck after free space rose")
	}
	// The size limit (measured from the files) still applies meanwhile.
	svc.SetStorageLimits(func() StorageLimits { return StorageLimits{MinFreeBytes: 100, MaxBytes: 20} })
	if deleted, _ := svc.retentionPass(context.Background(), now.Add(2*time.Hour)); deleted != 1 {
		t.Fatalf("size limit while free space is stuck: deleted %d, want 1", deleted)
	}
}

// A recording that cannot be deleted does not hold up the others, and
// what it would have freed does not count.
func TestRetentionFailedDeletionDoesNotBlock(t *testing.T) {
	svc, repo, _ := retentionService(t,
		oldRecording("new", "r", 1, latest(1)), oldRecording("stuck", "r", 9, latest(1)),
		oldRecording("old2", "r", 3, latest(1)), oldRecording("old3", "r", 2, latest(1)),
		oldRecording("space-stuck", "s", 8, keepSpace), oldRecording("space-ok", "s", 4, keepSpace))
	for _, id := range []string{"stuck", "space-stuck"} {
		rec, _ := repo.Get(context.Background(), id)
		edl := EDLPath(rec.OutputPath)
		_ = os.Remove(edl)
		if err := os.MkdirAll(filepath.Join(edl, "x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 60 bytes; the limit wants 10 gone beyond what expires.
	svc.SetStorageLimits(func() StorageLimits { return StorageLimits{MaxBytes: 20} })
	for pass := 0; pass < 3; pass++ {
		svc.retentionPass(context.Background(), time.Now().UTC())
	}
	for _, id := range []string{"old2", "old3", "space-ok"} {
		if rec, _ := repo.Get(context.Background(), id); rec != nil {
			t.Fatalf("%s was held up by a recording that cannot be deleted", id)
		}
	}
	for _, id := range []string{"new", "stuck", "space-stuck"} {
		if rec, _ := repo.Get(context.Background(), id); rec == nil {
			t.Fatalf("%s is gone", id)
		}
	}
	// A failed deletion does not use up the pass's limit either.
	plan := retentionPlan{max: 1, need: 10,
		expired:  []retentionDecision{{rec: models.Recording{ID: "a"}, size: 10}, {rec: models.Recording{ID: "b"}, size: 10}},
		forSpace: []retentionDecision{{rec: models.Recording{ID: "c"}, size: 10}}}
	done, short := plan.carryOut(func(d retentionDecision) bool { return d.rec.ID != "a" })
	if strings.Join(decided(done), ",") != "b" || short != 0 {
		t.Fatalf("carried out %v, short %d", decided(done), short)
	}
	plan.expired = nil
	done, short = plan.carryOut(func(retentionDecision) bool { return false })
	if len(done) != 0 || short != 10 {
		t.Fatalf("all failing: carried out %v, short %d (failed ones must not count as freed)", decided(done), short)
	}
}

// Files the worker may not delete are left out of the plan.
func TestPlanRetentionSkipsUndeletable(t *testing.T) {
	in := retentionInput{now: planNow, items: []retentionItem{
		finished("new", "r", 1, latest(1)),
		finished("outside", "r", 3, latest(1)),
		finished("old", "r", 2, latest(1)),
	}}
	in.items[1].undeletable = true
	if got, _ := planRetention(in); strings.Join(decided(got), ",") != "old" {
		t.Fatalf("planned %v", decided(got))
	}
}

// Comskip of a recording is stopped only when the recording really goes.
func TestRetentionStopsComskipOnlyWhenDeleting(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("new", "r", 1, latest(1)), oldRecording("old", "r", 2, latest(1)))
	planned, _ := repo.Get(context.Background(), "old")
	stopped := 0
	svc.comskipRunning, svc.comskipStop = "old", func() { stopped++ }
	_ = svc.SetProtected("old", true)
	if err := deletePlanned(svc, *planned); !errors.Is(err, errRetentionChanged) {
		t.Fatalf("err = %v", err)
	}
	if stopped != 0 {
		t.Fatal("comskip stopped for a recording that stays")
	}
	repo.recordings["old"] = *planned
	if err := deletePlanned(svc, *planned); err != nil {
		t.Fatal(err)
	}
	if stopped != 1 {
		t.Fatal("comskip of a deleted recording kept running")
	}
}

// Playing a recording while it is recorded never makes it watched: the
// players measure against what has been recorded so far.
func TestNotePlaybackWatchedOnlyWhenFinished(t *testing.T) {
	running := oldRecording("r1", "r", 0, keepWatched)
	running.Status = models.RecordingStatusRunning
	svc, repo, _ := retentionService(t, running)
	now := time.Now().UTC()
	if err := svc.notePlayback("p1", "r1", now, 3500, 100); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); rec.WatchedAt != nil || rec.LastPlayedAt == nil {
		t.Fatalf("running recording: watched %v played %v", rec.WatchedAt, rec.LastPlayedAt)
	}
	// Finished, an hour long: its own length counts, not the player's.
	rec, _ := repo.Get(context.Background(), "r1")
	start, end := now.Add(-2*time.Hour), now.Add(-time.Hour)
	rec.Status, rec.ActualStartAt, rec.ActualEndAt = models.RecordingStatusCompleted, &start, &end
	repo.recordings["r1"] = *rec
	if err := svc.notePlayback("p1", "r1", now, 1800, 100); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); rec.WatchedAt != nil {
		t.Fatal("half of it played counted as watched (the player's stale 100 %)")
	}
	if err := svc.notePlayback("p1", "r1", now, 3300, 50); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.Get(context.Background(), "r1"); rec.WatchedAt == nil {
		t.Fatal("55 of 60 minutes played is not watched")
	}
	// Without its recorded length, the player's percent counts.
	if got := playedPercent(models.Recording{}, 10, 95); got != 95 {
		t.Fatalf("playedPercent without length = %v", got)
	}
}

// Reading a recording's file (the playback pipeline, the stream endpoint)
// counts as playing it, so retention keeps it a while; anyone's read does.
func TestStreamAccessKeepsRecording(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("new", "r", 1, latest(1)), oldRecording("old", "r", 2, latest(1)))
	provider := NewStreamProvider(svc)
	if _, err := provider.GetDirectURL(context.Background(), "recording:old/old.ts"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if rec, _ := repo.Get(context.Background(), "old"); rec.LastPlayedAt != nil {
			if rec.WatchedAt != nil {
				t.Fatal("a stream read counted as watched")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("opening the file was not noted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if deleted, _ := svc.retentionPass(context.Background(), time.Now().UTC()); deleted != 0 {
		t.Fatal("a recording being played was deleted")
	}
}

// Saving a keep again applies it again: a save whose apply failed is
// repaired by saving once more.
type failingApply struct {
	*fakeRecordingRepo
	fail bool
}

func (f *failingApply) ApplyRuleKeep(ctx context.Context, ruleID string, keep models.RecordingKeep) (int64, error) {
	if f.fail {
		return 0, errors.New("database gone")
	}
	return f.fakeRecordingRepo.ApplyRuleKeep(ctx, ruleID, keep)
}

func TestUpdateRuleReappliesKeep(t *testing.T) {
	rules := &fakeRuleRepo{rules: map[string]models.RecordingRule{"r": {ID: "r", UserID: "p1", MatchType: models.RecordingRuleMatchTitle, Pattern: "x", Enabled: true}}}
	svc, repo, _ := retentionService(t, oldRecording("a", "r", 1, keepAll))
	apply := &failingApply{fakeRecordingRepo: repo, fail: true}
	svc.SetRetentionRepository(apply)
	svc.rules = rules
	svc.ruleWake = make(chan struct{}, 1)
	keep := models.RecordingKeep{Mode: "latest", N: 3}
	if _, err := svc.UpdateRule("r", models.UpdateRecordingRuleRequest{Keep: &keep}); err == nil {
		t.Fatal("a failed apply was not reported")
	}
	if rules.rules["r"].Keep != latest(3) {
		t.Fatalf("rule keep = %+v", rules.rules["r"].Keep)
	}
	apply.fail = false
	if _, err := svc.UpdateRule("r", models.UpdateRecordingRuleRequest{Keep: &keep}); err != nil {
		t.Fatal(err)
	}
	if a, _ := repo.Get(context.Background(), "a"); a.Keep != latest(3) {
		t.Fatalf("saving the same keep again left the recording at %+v", a.Keep)
	}
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("the repaired keep did not wake retention")
	}
}

// --- the server's default keep -----------------------------------------------

// deletePlanned deletes a recording planned with its keep resolved now.
func deletePlanned(svc *Service, planned models.Recording) error {
	return svc.deleteForRetention(context.Background(), planned, planned.Keep.Resolve(svc.DefaultKeep()), "test")
}

func TestNormalizeDefaultKeep(t *testing.T) {
	cases := []struct {
		in      models.RecordingKeep
		want    models.RecordingKeep
		wantErr bool
	}{
		{in: models.RecordingKeep{}, want: keepAll},
		{in: models.RecordingKeep{Mode: " Latest ", N: 5}, want: latest(5)},
		{in: models.RecordingKeep{Mode: "space", N: 5}, want: keepSpace},
		{in: days(1000), want: days(1000)},
		{in: keepDefault, wantErr: true},
		{in: days(0), wantErr: true},
		{in: latest(1001), wantErr: true},
		{in: models.RecordingKeep{Mode: "forever"}, wantErr: true},
	}
	for _, tc := range cases {
		got, err := NormalizeDefaultKeep(tc.in)
		if tc.wantErr {
			if !errors.Is(err, ErrInvalidDefaultKeep) {
				t.Errorf("NormalizeDefaultKeep(%+v) err = %v, want ErrInvalidDefaultKeep", tc.in, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizeDefaultKeep(%+v) = %+v, %v; want %+v", tc.in, got, err, tc.want)
		}
	}
}

func TestResolveKeep(t *testing.T) {
	cases := []struct {
		keep, def, want models.RecordingKeep
	}{
		{keep: keepDefault, def: latest(4), want: latest(4)},
		{keep: keepDefault, def: models.RecordingKeep{}, want: keepAll},
		{keep: keepDefault, def: keepDefault, want: keepAll},
		{keep: models.RecordingKeep{}, def: latest(4), want: keepAll},
		{keep: days(2), def: latest(4), want: days(2)},
		{keep: keepAll, def: keepSpace, want: keepAll},
	}
	for _, tc := range cases {
		if got := tc.keep.Resolve(tc.def); got != tc.want {
			t.Errorf("%+v.Resolve(%+v) = %+v, want %+v", tc.keep, tc.def, got, tc.want)
		}
	}
	if got := (models.RecordingKeep{}).RuleKeep(); got != keepDefault {
		t.Errorf("a rule without a keep = %+v", got)
	}
	if got := latest(2).RuleKeep(); got != latest(2) {
		t.Errorf("a rule's own keep = %+v", got)
	}
}

func TestDefaultKeepOfService(t *testing.T) {
	svc := &Service{}
	if got := svc.DefaultKeep(); got != keepAll {
		t.Fatalf("unset default = %+v", got)
	}
	svc.SetDefaultKeep(func() models.RecordingKeep { return models.RecordingKeep{Mode: "LATEST", N: 3} })
	if got := svc.DefaultKeep(); got != latest(3) {
		t.Fatalf("default = %+v", got)
	}
	// One that is not valid (a hand-edited settings file) deletes nothing.
	for _, bad := range []models.RecordingKeep{latest(0), keepDefault, {Mode: "forever"}} {
		svc.SetDefaultKeep(func() models.RecordingKeep { return bad })
		if got := svc.DefaultKeep(); got != keepAll {
			t.Fatalf("invalid default %+v read as %+v", bad, got)
		}
	}
}

func TestPlanRetentionResolvesDefaultKeep(t *testing.T) {
	items := []retentionItem{
		finished("d1", "r", 1, keepDefault), finished("d2", "r", 2, keepDefault), finished("d3", "r", 3, keepDefault),
		finished("own", "o", 400, keepAll), finished("single", "", 400, keepAll),
	}
	if got, _ := planRetention(retentionInput{now: planNow, items: items}); len(got) != 0 {
		t.Fatalf("an unset default (keep all) deleted %v", decided(got))
	}
	got, _ := planRetention(retentionInput{now: planNow, items: items, defaultKeep: latest(1)})
	if ids := decided(got); strings.Join(ids, ",") != "d3,d2" {
		t.Fatalf("default latest 1 deleted %v, want d3,d2", ids)
	}
	for _, d := range got {
		if d.keep != latest(1) {
			t.Fatalf("decision keep = %+v, want the resolved default", d.keep)
		}
	}
	got, _ = planRetention(retentionInput{now: planNow, items: items, defaultKeep: keepSpace, maxBytes: 350})
	if ids := decided(got); strings.Join(ids, ",") != "d3,d2" {
		t.Fatalf("default space deleted %v, want d3,d2 (oldest first, only those following the default)", ids)
	}
}

// Changing the server's default keep applies to the recordings that follow
// it, like a rule's keep change: the next pass (woken at once) goes by it.
func TestRetentionFollowsDefaultKeepChange(t *testing.T) {
	svc, repo, _ := retentionService(t,
		oldRecording("new", "r", 1, keepDefault), oldRecording("old", "r", 2, keepDefault), oldRecording("own", "o", 3, keepAll))
	if deleted, _ := svc.retentionPass(context.Background(), time.Now().UTC()); deleted != 0 {
		t.Fatalf("deleted %d with the default keep all", deleted)
	}
	def := keepAll
	svc.SetDefaultKeep(func() models.RecordingKeep { return def })
	def = latest(1)
	svc.DefaultKeepChanged()
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("a default keep change did not wake retention")
	}
	if deleted, _ := svc.retentionPass(context.Background(), time.Now().UTC()); deleted != 1 {
		t.Fatalf("deleted %d after the default became latest 1, want 1", deleted)
	}
	if rec, _ := repo.Get(context.Background(), "old"); rec != nil {
		t.Fatal("the older recording following the default was kept")
	}
	for _, id := range []string{"new", "own"} {
		if rec, _ := repo.Get(context.Background(), id); rec == nil {
			t.Fatalf("%s was deleted", id)
		}
	}
	// Without retention a change wakes nothing (and does not block).
	plain := &Service{retentionWake: make(chan struct{}, 1)}
	plain.DefaultKeepChanged()
	select {
	case <-plain.retentionWake:
		t.Fatal("woke without retention")
	default:
	}
}

// A deletion planned under one default keep is not carried out after the
// default changed to one that keeps the recording.
func TestRetentionRechecksDefaultKeep(t *testing.T) {
	svc, repo, _ := retentionService(t, oldRecording("new", "r", 1, keepDefault), oldRecording("old", "r", 2, keepDefault))
	def := latest(1)
	svc.SetDefaultKeep(func() models.RecordingKeep { return def })
	planned, _ := repo.Get(context.Background(), "old")
	keep := planned.Keep.Resolve(svc.DefaultKeep())
	def = keepAll
	if err := svc.deleteForRetention(context.Background(), *planned, keep, "test"); !errors.Is(err, errRetentionChanged) {
		t.Fatalf("err = %v, want errRetentionChanged", err)
	}
	if !exists(planned.OutputPath) {
		t.Fatal("deleted after the default changed")
	}
	def = latest(1)
	if err := svc.deleteForRetention(context.Background(), *planned, keep, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestRulesFollowTheDefaultKeep(t *testing.T) {
	// A new rule without a keep follows the default; rules switch between
	// the default and a keep of their own, and their recordings follow.
	rules := &fakeRuleRepo{rules: map[string]models.RecordingRule{}}
	svc, repo, _ := retentionService(t, oldRecording("a", "", 1, keepDefault))
	svc.rules = rules
	svc.ruleWake = make(chan struct{}, 1)
	rule, err := svc.CreateRule(models.RecordingRule{UserID: "p1", MatchType: models.RecordingRuleMatchTitle, Pattern: "News", ChannelID: "c1", TvgID: "news.1"})
	if err != nil || rule.Keep != keepDefault {
		t.Fatalf("new rule keep = %+v, %v", rule.Keep, err)
	}
	a := repo.recordings["a"]
	a.KeepGroup = rule.ID
	repo.recordings["a"] = a
	if _, err := svc.UpdateRule(rule.ID, models.UpdateRecordingRuleRequest{Keep: &models.RecordingKeep{Mode: "days", N: 3}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Get(context.Background(), "a"); got.Keep != days(3) {
		t.Fatalf("recording keep = %+v", got.Keep)
	}
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("a keep of its own did not wake retention")
	}
	if _, err := svc.UpdateRule(rule.ID, models.UpdateRecordingRuleRequest{Keep: &models.RecordingKeep{Mode: "default"}}); err != nil {
		t.Fatal(err)
	}
	if rules.rules[rule.ID].Keep != keepDefault {
		t.Fatalf("rule keep = %+v", rules.rules[rule.ID].Keep)
	}
	if got, _ := repo.Get(context.Background(), "a"); got.Keep != keepDefault {
		t.Fatalf("recording keep back to the default = %+v", got.Keep)
	}
	select {
	case <-svc.retentionWake:
	default:
		t.Fatal("switching to the default did not wake retention")
	}
}

func TestExpandedAiringsCopyDefaultKeep(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	ch := Channel{ID: "c1", TvgID: "one", Name: "One", SourceURL: "http://tv.example/1"}
	for _, keep := range []models.RecordingKeep{keepDefault, {}} {
		rules := &scheduleRuleRepo{all: []models.RecordingRule{{ID: "rule-1", UserID: "p1", MatchType: models.RecordingRuleMatchTitle,
			Pattern: "News", ChannelID: "c1", Enabled: true, Keep: keep}}}
		s := &Service{repo: newFakeRecordingRepo(), rules: rules,
			epg: airingSchedule{"one": {{Title: "News", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)}}}}
		s.channels = fixedChannels{ch}
		s.expandEnabledRules()
		if len(rules.created) != 1 || rules.created[0].Keep != keepDefault {
			t.Fatalf("rule keep %+v: scheduled %+v", keep, rules.created)
		}
	}
}

type failingRuleDelete struct{ *fakeRuleRepo }

func (failingRuleDelete) DeleteRule(context.Context, string) error {
	return errors.New("database gone")
}

func TestDeleteRuleFreezesDefaultKeep(t *testing.T) {
	// A deleted rule's recordings keep what they kept then, not the
	// default's later changes; those of a keep of its own stay as they are.
	svc, repo, _ := retentionService(t,
		oldRecording("a", "follows", 1, keepDefault), oldRecording("b", "own", 1, days(3)), oldRecording("c", "kept", 1, keepDefault))
	svc.SetDefaultKeep(func() models.RecordingKeep { return latest(4) })
	rules := &fakeRuleRepo{rules: map[string]models.RecordingRule{
		"follows": {ID: "follows", UserID: "p1", Keep: keepDefault},
		"own":     {ID: "own", UserID: "p1", Keep: days(3)},
		"kept":    {ID: "kept", UserID: "p1"}, // from before retention: the default
	}}
	svc.rules = rules
	for _, id := range []string{"follows", "own"} {
		if err := svc.DeleteRule(id); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := repo.Get(context.Background(), "a"); got.Keep != latest(4) {
		t.Fatalf("recording of a default rule = %+v, want the default then", got.Keep)
	}
	if got, _ := repo.Get(context.Background(), "b"); got.Keep != days(3) {
		t.Fatalf("recording of a rule with its own keep = %+v", got.Keep)
	}
	// A failed delete leaves the rule and its recordings following the default.
	svc.rules = failingRuleDelete{rules}
	if err := svc.DeleteRule("kept"); err == nil {
		t.Fatal("delete did not fail")
	}
	if got, _ := repo.Get(context.Background(), "c"); got.Keep != keepDefault {
		t.Fatalf("recording after a failed delete = %+v", got.Keep)
	}
	if _, ok := rules.rules["kept"]; !ok {
		t.Fatal("rule gone after a failed delete")
	}
	// Without the default set it freezes to keep all.
	svc.rules = rules
	svc.SetDefaultKeep(nil)
	if err := svc.DeleteRule("kept"); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Get(context.Background(), "c"); got.Keep != keepAll {
		t.Fatalf("recording frozen without a default = %+v", got.Keep)
	}
}

func TestPreviewDefaultKeep(t *testing.T) {
	// Five recordings follow the default, one keeps its own (days 1, of
	// which it already deletes the older one), one is single.
	recs := []models.Recording{}
	for i := 1; i <= 5; i++ {
		recs = append(recs, oldRecording("d"+strconv.Itoa(i), "r", i, keepDefault))
	}
	recs = append(recs, oldRecording("own", "o", 3, days(1)), oldRecording("single", "", 9, keepAll))
	svc, repo, _ := retentionService(t, recs...)
	svc.SetDefaultKeep(func() models.RecordingKeep { return keepAll })

	for _, tc := range []struct {
		keep  models.RecordingKeep
		count int
	}{
		{keepAll, 0},
		{latest(2), 3},
		{days(2), 3}, // 3, 4 and 5 days old
		{latest(9), 0},
		{keepWatchedMode(), 0}, // none watched
	} {
		got, err := svc.PreviewDefaultKeep(context.Background(), tc.keep)
		if err != nil || got.Recordings != tc.count || got.Bytes != int64(10*tc.count) || got.Keep != tc.keep {
			t.Errorf("%+v: %+v, %v; want %d", tc.keep, got, err, tc.count)
		}
	}
	// Only what the change adds: with a default of the latest 2, the latest 1 adds one.
	svc.SetDefaultKeep(func() models.RecordingKeep { return latest(2) })
	if got, _ := svc.PreviewDefaultKeep(context.Background(), latest(1)); got.Recordings != 1 {
		t.Errorf("latest 2 -> 1: %+v", got)
	}
	if _, err := svc.PreviewDefaultKeep(context.Background(), models.RecordingKeep{Mode: "default"}); !errors.Is(err, ErrInvalidDefaultKeep) {
		t.Errorf("default as the default: %v", err)
	}
	// A preview deletes nothing.
	if len(repo.recordings) != 7 {
		t.Fatalf("preview deleted recordings: %d left", len(repo.recordings))
	}
}

func keepWatchedMode() models.RecordingKeep {
	return models.RecordingKeep{Mode: models.RecordingKeepWatched}
}
