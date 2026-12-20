package recordings

import (
	"context"
	"errors"
	"fmt"
	"log"
	"novastream/models"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// freeSpaceWait: a pass deleted freed bytes while the disk had free bytes
// free, below the free-space limit.
type freeSpaceWait struct {
	free  int64
	freed int64
	at    time.Time
}

// freeSpaceStuck reports whether free space has yet to follow the last
// deletions for the free-space limit. Snapshots, files still open, thin or
// network volumes can keep deleted space from coming back (or bring it back
// late), and space taken by other files is no recording's to give back:
// deleting more each pass would delete every recording that may go for
// space. So after deletions for that limit, more go only once free space
// rose by at least half of what was deleted (or reached the limit).
func (s *Service) freeSpaceStuck(free, minFree int64, now time.Time) bool {
	w := s.freeWait
	if w == nil {
		return false
	}
	if free >= minFree || free-w.free >= w.freed/2 {
		s.freeWait = nil
		return false
	}
	s.retentionWarn("free-stuck", time.Hour, "retention: free space on the recordings disk has not risen since %s of recordings were deleted at %s (free %s, want %s); deleting no more for the free-space limit until it does",
		formatBytes(w.freed), w.at.Format(time.RFC3339), formatBytes(free), formatBytes(minFree))
	return true
}

// retentionWarn logs a retention warning at most once per every for its
// key. Called with retentionMu held.
func (s *Service) retentionWarn(key string, every time.Duration, format string, args ...any) {
	now := time.Now()
	if s.retentionWarned == nil {
		s.retentionWarned = map[string]time.Time{}
	}
	if last, ok := s.retentionWarned[key]; ok && now.Sub(last) < every {
		return
	}
	if len(s.retentionWarned) > 4096 {
		for k, at := range s.retentionWarned {
			if now.Sub(at) > 24*time.Hour {
				delete(s.retentionWarned, k)
			}
		}
	}
	s.retentionWarned[key] = now
	log.Printf("[recordings] "+format, args...)
}

// deleteForRetention deletes a recording a pass planned to delete with keep
// (its keep as the pass resolved it), once it has checked again under the
// recording's row lock that nothing changed: no recording, protection,
// playback or keep since, nor the server's default keep it follows.
func (s *Service) deleteForRetention(ctx context.Context, planned models.Recording, keep models.RecordingKeep, reason string) error {
	defer s.lockRecording(planned.ID)()
	latest, err := s.Get(planned.ID)
	if errors.Is(err, ErrRecordingNotFound) {
		return errRetentionChanged
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	_, active := s.active[planned.ID]
	s.mu.Unlock()
	if active || latest.Protected || !sameForRetention(planned, *latest) || latest.Keep.Resolve(s.DefaultKeep()) != keep {
		return errRetentionChanged
	}
	switch latest.Status {
	case models.RecordingStatusCompleted, models.RecordingStatusFailed, models.RecordingStatusCancelled:
	default:
		return errRetentionChanged
	}
	path, err := s.sandboxedRecordingPath(latest.OutputPath)
	if err != nil {
		return err
	}
	// Only now that it goes: an analysis of it stops (one of a recording
	// that stays would not be queued again). Comskip writes its result
	// under this lock, so it cannot bring an EDL back after the delete.
	s.cancelComskip(planned.ID)
	if err := removeRecordingFiles(path); err != nil {
		return err
	}
	if err := s.repo.Delete(ctx, latest.ID); err != nil {
		return err
	}
	log.Printf("[recordings] retention: deleted recording id=%s profile=%s title=%q end=%s reason=%q",
		latest.ID, latest.UserID, latest.Title, recordingEnd(*latest).Format(time.RFC3339), reason)
	return nil
}

// sameForRetention: nothing a deletion depends on changed.
func sameForRetention(a, b models.Recording) bool {
	return a.Status == b.Status && a.OutputPath == b.OutputPath && a.Protected == b.Protected &&
		a.Keep.Effective() == b.Keep.Effective() && a.KeepGroup == b.KeepGroup &&
		a.UpdatedAt.Equal(b.UpdatedAt) && a.EndAt.Equal(b.EndAt) && a.PaddingAfterSeconds == b.PaddingAfterSeconds &&
		sameTime(a.WatchedAt, b.WatchedAt) && sameTime(a.LastPlayedAt, b.LastPlayedAt)
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// sandboxedRecordingPath is the absolute path of a recording file the
// worker may delete: inside the recordings directory (also with symlinks
// resolved) and a regular file, or missing.
func (s *Service) sandboxedRecordingPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errOutsideRecordings
	}
	root, err := filepath.Abs(s.outputDir)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if !pathWithin(root, abs) {
		return "", fmt.Errorf("%w: %s", errOutsideRecordings, abs)
	}
	if realRoot, err := filepath.EvalSymlinks(root); err == nil {
		if realDir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil && !pathWithin(realRoot, filepath.Join(realDir, filepath.Base(abs))) {
			return "", fmt.Errorf("%w: %s", errOutsideRecordings, abs)
		}
	}
	info, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return abs, nil
		}
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file: %s", abs)
	}
	return abs, nil
}

// pathWithin reports whether path is below root (not root itself).
func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeRecordingFiles removes a recording's commercial breaks and then its
// file; a file already gone is fine. The breaks go first: when they cannot
// be removed the recording is left whole (and playable) rather than as a
// row without its file.
func removeRecordingFiles(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := removeEDL(path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete recording file: %w", err)
	}
	return nil
}

// regularFileSize is the size of a regular file, 0 for anything else.
func regularFileSize(path string) int64 {
	if strings.TrimSpace(path) == "" {
		return 0
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	return info.Size()
}

func formatBytes(n int64) string {
	const gb = 1 << 30
	if n >= gb {
		return strconv.FormatFloat(float64(n)/gb, 'f', 1, 64) + " GB"
	}
	return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// --- protection, watched, storage ------------------------------------------
