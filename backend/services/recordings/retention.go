package recordings

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

// Recording retention: a rule's keep says which of its recordings stay
// (models.RecordingKeep; "default" is the server's default keep), and
// server-wide storage limits say how much space recordings may take. A
// worker deletes what they let go, only ever finished recordings, inside
// the recordings directory, and never protected ones. Without a keep other
// than "all" and without limits nothing is deleted.

var (
	// ErrInvalidKeep is a keep the rules cannot use.
	ErrInvalidKeep = errors.New("keep must be default, all, watched or space, or latest or days with a number from 1 to 1000")
	// ErrInvalidDefaultKeep is a server default keep that cannot be used.
	ErrInvalidDefaultKeep = errors.New("the default keep must be all, watched or space, or latest or days with a number from 1 to 1000")
	// ErrRetentionUnavailable: no retention store is configured.
	ErrRetentionUnavailable = errors.New("recording retention is unavailable")
	// errRetentionChanged: the recording changed since the pass planned its
	// deletion (the next pass looks again).
	errRetentionChanged = errors.New("recording changed since it was planned for deletion")
	// errOutsideRecordings: a path the worker must not delete.
	errOutsideRecordings = errors.New("recording file is outside the recordings directory")
)

const (
	// retentionFirstPass is how long after Start the first pass runs.
	retentionFirstPass = 2 * time.Minute
	// retentionInterval is how often passes run without a wake.
	retentionInterval = 10 * time.Minute
	// retentionSettle: a recording is kept at least this long after its
	// padded end (the recorder may still be finishing it).
	retentionSettle = 10 * time.Minute
	// retentionPlayedGrace: a recording played this recently is kept.
	retentionPlayedGrace = 4 * time.Hour
	// retentionWatchedGrace: a "keep until watched" recording goes this long
	// after it was last played (or marked watched).
	retentionWatchedGrace = 24 * time.Hour
	// retentionMaxDeletions bounds one pass; the next pass carries on.
	retentionMaxDeletions = 100
	// playbackNoteInterval: playback of one recording is written at most this
	// often (heartbeats come every few seconds).
	playbackNoteInterval = 5 * time.Minute
	// watchedPercent is how far a recording must be played to be watched.
	watchedPercent = 90.0
)

// StorageLimits are the server-wide limits for recordings in bytes (0 = off).
type StorageLimits struct {
	MaxBytes     int64
	MinFreeBytes int64
}

// NormalizeKeep checks a rule's keep and puts it in its stored form: an
// empty mode is "default" (the server's default keep), latest and days need
// N from 1 to 1000, the other modes have no N.
func NormalizeKeep(keep models.RecordingKeep) (models.RecordingKeep, error) {
	mode := models.RecordingKeepMode(strings.ToLower(strings.TrimSpace(string(keep.Mode))))
	if mode == "" || mode == models.RecordingKeepDefault {
		return models.RecordingKeep{Mode: models.RecordingKeepDefault}, nil
	}
	return normalizeExplicitKeep(models.RecordingKeep{Mode: mode, N: keep.N})
}

// NormalizeDefaultKeep checks the server's default keep and puts it in its
// stored form: as NormalizeKeep, but an empty mode is "all" and "default"
// is not allowed.
func NormalizeDefaultKeep(keep models.RecordingKeep) (models.RecordingKeep, error) {
	mode := models.RecordingKeepMode(strings.ToLower(strings.TrimSpace(string(keep.Mode))))
	if mode == "" {
		mode = models.RecordingKeepAll
	}
	normalized, err := normalizeExplicitKeep(models.RecordingKeep{Mode: mode, N: keep.N})
	if err != nil {
		return models.RecordingKeep{}, ErrInvalidDefaultKeep
	}
	return normalized, nil
}

func normalizeExplicitKeep(keep models.RecordingKeep) (models.RecordingKeep, error) {
	switch keep.Mode {
	case models.RecordingKeepAll, models.RecordingKeepWatched, models.RecordingKeepSpace:
		return models.RecordingKeep{Mode: keep.Mode}, nil
	case models.RecordingKeepLatest, models.RecordingKeepDays:
		if keep.N < 1 || keep.N > models.MaxRecordingKeepN {
			return models.RecordingKeep{}, ErrInvalidKeep
		}
		return keep, nil
	}
	return models.RecordingKeep{}, ErrInvalidKeep
}

// SetDefaultKeep gives the service the server's default keep, what rules and
// recordings that keep "default" follow (read where it is used, so a
// settings change applies without a restart; see DefaultKeepChanged).
func (s *Service) SetDefaultKeep(keep func() models.RecordingKeep) {
	s.defaultKeep = keep
}

// DefaultKeep is the server's default keep. One that is not set or not valid
// keeps all, so it deletes nothing.
func (s *Service) DefaultKeep() models.RecordingKeep {
	if s.defaultKeep == nil {
		return models.RecordingKeep{Mode: models.RecordingKeepAll}
	}
	keep, err := NormalizeDefaultKeep(s.defaultKeep())
	if err != nil {
		return models.RecordingKeep{Mode: models.RecordingKeepAll}
	}
	return keep
}

// DefaultKeepChanged asks for a retention pass after the server's default
// keep changed, as a rule's keep change does: it applies to the recordings
// that keep "default" at once.
func (s *Service) DefaultKeepChanged() {
	if s.retention != nil {
		s.wakeRetention()
	}
}

// SetRetentionRepository enables retention (the worker, protection, watched
// tracking and storage use).
func (s *Service) SetRetentionRepository(repo datastore.RecordingRetentionRepository) {
	s.retention = repo
}

// SetStorageLimits gives the worker the current storage limits (read on each
// pass, so settings changes apply without a restart).
func (s *Service) SetStorageLimits(limits func() StorageLimits) {
	s.storageLimits = limits
}

func (s *Service) currentStorageLimits() StorageLimits {
	if s.storageLimits == nil {
		return StorageLimits{}
	}
	limits := s.storageLimits()
	limits.MaxBytes = max64(0, limits.MaxBytes)
	limits.MinFreeBytes = max64(0, limits.MinFreeBytes)
	return limits
}

func (s *Service) freeSpace() (int64, bool) {
	free := s.diskFree
	if free == nil {
		free = diskFree
	}
	return free(s.outputDir)
}

// wakeRetention asks for a retention pass soon.
func (s *Service) wakeRetention() {
	select {
	case s.retentionWake <- struct{}{}:
	default:
	}
}

func (s *Service) retentionLoop() {
	defer s.wg.Done()
	timer := time.NewTimer(retentionFirstPass)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			s.retentionPass(s.ctx, time.Now().UTC())
			timer.Reset(retentionInterval)
		case <-s.retentionWake:
			s.retentionPass(s.ctx, time.Now().UTC())
		}
	}
}

// retentionPass runs one pass: plans with the current files, limits and free
// space, then deletes. Passes never overlap.
func (s *Service) retentionPass(ctx context.Context, now time.Time) (deleted int, freed int64) {
	if s.retention == nil || !s.retentionMu.TryLock() {
		return 0, 0
	}
	defer s.retentionMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	items, err := s.retentionItems(ctx, true)
	if err != nil {
		log.Printf("[recordings] retention: list recordings failed: %v", err)
		return 0, 0
	}
	limits := s.currentStorageLimits()
	in := retentionInput{now: now, items: items, defaultKeep: s.DefaultKeep(), maxBytes: limits.MaxBytes, minFreeBytes: limits.MinFreeBytes}
	freeStuck := false
	if limits.MinFreeBytes > 0 {
		in.freeBytes, in.freeKnown = s.freeSpace()
		if in.freeKnown && s.freeSpaceStuck(in.freeBytes, limits.MinFreeBytes, now) {
			// Deleting more would not help (or not yet): only the size
			// limit applies until free space follows.
			in.freeKnown, freeStuck = false, true
		}
	} else {
		s.freeWait = nil
	}
	freeShort := in.freeKnown && in.minFreeBytes > 0 && in.freeBytes < in.minFreeBytes
	plan := makeRetentionPlan(in)
	done, shortfall := plan.carryOut(func(d retentionDecision) bool {
		if ctx.Err() != nil {
			return false
		}
		if err := s.deleteForRetention(ctx, d.rec, d.keep, d.reason); err != nil {
			if !errors.Is(err, errRetentionChanged) {
				s.retentionWarn("failed:"+d.rec.ID, time.Hour, "retention: not deleting recording id=%s title=%q: %v", d.rec.ID, d.rec.Title, err)
			}
			return false
		}
		return true
	})
	for _, d := range done {
		freed += d.size
	}
	deleted = len(done)
	if deleted > 0 {
		log.Printf("[recordings] retention: deleted %d recordings, freed %s", deleted, formatBytes(freed))
	}
	if freeShort && freed > 0 {
		// Free space must follow before more goes for the free-space limit.
		s.freeWait = &freeSpaceWait{free: in.freeBytes, freed: freed, at: now}
	}
	if shortfall > 0 {
		s.retentionWarn("shortfall", time.Hour, "retention: recordings exceed the storage limits by %s, and no other recording may be deleted for space", formatBytes(shortfall))
	}
	s.retentionState.Lock()
	s.retentionState.shortfall, s.retentionState.freeStuck = shortfall, freeStuck
	s.retentionState.Unlock()
	return deleted, freed
}

// retentionItems lists the recordings a pass considers, with their files'
// sizes; warn logs (now and then) those it may never delete.
func (s *Service) retentionItems(ctx context.Context, warn bool) ([]retentionItem, error) {
	rows, err := s.retention.ListRetentionCandidates(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	active := make(map[string]bool, len(s.active))
	for id := range s.active {
		active[id] = true
	}
	s.mu.Unlock()
	items := make([]retentionItem, 0, len(rows))
	for _, rec := range rows {
		it := retentionItem{rec: rec, size: regularFileSize(rec.OutputPath), active: active[rec.ID]}
		if _, err := s.sandboxedRecordingPath(rec.OutputPath); err != nil {
			it.undeletable = true
			if warn {
				s.retentionWarn("undeletable:"+rec.ID, 24*time.Hour, "retention: never deleting recording id=%s title=%q: %v", rec.ID, rec.Title, err)
			}
		}
		items = append(items, it)
	}
	return items, nil
}

// PreviewDefaultKeep is what making keep the server's default keep would
// delete now: the recordings retention passes would delete with it but not
// with the current default (all passes together, not only the next one's
// share). Nothing is deleted.
func (s *Service) PreviewDefaultKeep(ctx context.Context, keep models.RecordingKeep) (models.RecordingKeepPreview, error) {
	keep, err := NormalizeDefaultKeep(keep)
	if err != nil {
		return models.RecordingKeepPreview{}, err
	}
	preview := models.RecordingKeepPreview{Keep: keep}
	if s.retention == nil {
		return preview, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	items, err := s.retentionItems(ctx, false)
	if err != nil {
		return preview, err
	}
	limits := s.currentStorageLimits()
	in := retentionInput{now: time.Now(), items: items, defaultKeep: s.DefaultKeep(),
		maxBytes: limits.MaxBytes, minFreeBytes: limits.MinFreeBytes, maxDeletions: len(items) + 1}
	if limits.MinFreeBytes > 0 {
		in.freeBytes, in.freeKnown = s.freeSpace()
	}
	now, _ := planRetention(in)
	deletedNow := make(map[string]bool, len(now))
	for _, d := range now {
		deletedNow[d.rec.ID] = true
	}
	in.defaultKeep = keep
	then, _ := planRetention(in)
	for _, d := range then {
		if !deletedNow[d.rec.ID] {
			preview.Recordings++
			preview.Bytes += d.size
		}
	}
	return preview, nil
}
