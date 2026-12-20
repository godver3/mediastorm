package recordings

import (
	"context"
	"errors"
	"log"
	"novastream/models"
	"strings"
	"time"
)

// SetProtected protects a recording from automatic deletion, or lifts that.
func (s *Service) SetProtected(id string, protected bool) error {
	if s.retention == nil {
		return ErrRetentionUnavailable
	}
	unlock := s.lockRecording(id)
	if _, err := s.Get(id); err != nil {
		unlock()
		return err
	}
	err := s.retention.SetProtected(context.Background(), id, protected)
	unlock()
	if err == nil && !protected {
		s.wakeRetention()
	}
	return err
}

// SetWatched marks a recording watched or unwatched. With userID set, only
// that profile's recording.
func (s *Service) SetWatched(userID, id string, watched bool) error {
	if s.retention == nil {
		return ErrRetentionUnavailable
	}
	defer s.lockRecording(id)()
	rec, err := s.Get(id)
	if err != nil {
		return err
	}
	if userID = strings.TrimSpace(userID); userID != "" && rec.UserID != userID {
		return ErrRecordingNotFound
	}
	if watched {
		return s.retention.MarkWatched(context.Background(), id, time.Now().UTC())
	}
	return s.retention.ClearWatched(context.Background(), id)
}

// RecordingIDFromItemID finds the recording a playback item ID names: the
// web player's "recording:<id>/<file>" and the native clients' recording
// stream URLs (".../live/recordings/<id>/...").
func RecordingIDFromItemID(itemID string) (string, bool) {
	itemID = strings.TrimSpace(itemID)
	var rest string
	if len(itemID) > len("recording:") && strings.EqualFold(itemID[:len("recording:")], "recording:") {
		rest = itemID[len("recording:"):]
	} else if i := strings.Index(itemID, "/live/recordings/"); i >= 0 {
		rest = itemID[i+len("/live/recordings/"):]
	} else {
		return "", false
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if rest == "" || len(rest) > 64 {
		return "", false
	}
	for _, r := range rest {
		if !(r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return "", false
		}
	}
	return rest, true
}

// NotePlayback takes a playback progress report (history's raw item ID,
// before it normalises it): a profile's playback of its recording.
func (s *Service) NotePlayback(userID, itemID string, position, percent float64) {
	if id, ok := RecordingIDFromItemID(itemID); ok {
		s.NoteRecordingPlayback(userID, id, position, percent)
	}
}

// NoteRecordingPlayback records that a profile played its recording, to
// position seconds or, as the player saw it, percent of it (watched from
// 90 %, see playedPercent). It returns at once; the write happens at most
// every few minutes per recording.
func (s *Service) NoteRecordingPlayback(userID, recordingID string, position, percent float64) {
	userID, recordingID = strings.TrimSpace(userID), strings.TrimSpace(recordingID)
	if s.retention == nil || userID == "" || recordingID == "" {
		return
	}
	now := time.Now().UTC()
	if !s.shouldNotePlayback(userID, recordingID, now, percent >= watchedPercent) {
		return
	}
	go func() {
		if err := s.notePlayback(userID, recordingID, now, position, percent); err != nil {
			log.Printf("[recordings] note playback of recording %s failed: %v", recordingID, err)
		}
	}()
}

// NoteStreamAccess notes that a recording's file is being read (its stream
// endpoint, or the playback pipeline opening it), by anyone allowed to: a
// playback that sends no progress (a direct link, a player reporting only
// at the end) keeps the recording from being deleted while it plays, as
// progress reports do. Not a watch: it only counts as played.
func (s *Service) NoteStreamAccess(recordingID string) {
	recordingID = strings.TrimSpace(recordingID)
	if s.retention == nil || recordingID == "" {
		return
	}
	now := time.Now().UTC()
	if !s.shouldNotePlayback("\x00stream", recordingID, now, false) {
		return
	}
	go func() {
		rec, err := s.Get(recordingID)
		if err != nil {
			return
		}
		if err := s.notePlayback(rec.UserID, recordingID, now, 0, 0); err != nil {
			log.Printf("[recordings] note stream of recording %s failed: %v", recordingID, err)
		}
	}()
}

type playbackNote struct {
	at      time.Time
	watched bool
}

// shouldNotePlayback throttles playback writes: one per recording and
// profile every playbackNoteInterval, except the one that makes it watched.
func (s *Service) shouldNotePlayback(userID, recordingID string, now time.Time, watched bool) bool {
	s.playMu.Lock()
	defer s.playMu.Unlock()
	if s.playNotes == nil {
		s.playNotes = map[string]playbackNote{}
	}
	key := userID + "\x00" + recordingID
	prev, seen := s.playNotes[key]
	if seen && now.Sub(prev.at) < playbackNoteInterval && (!watched || prev.watched) {
		return false
	}
	if len(s.playNotes) > 1024 {
		for k, note := range s.playNotes {
			if now.Sub(note.at) >= playbackNoteInterval {
				delete(s.playNotes, k)
			}
		}
	}
	s.playNotes[key] = playbackNote{at: now, watched: watched || (seen && prev.watched)}
	return true
}

// notePlayback writes a playback, only for the recording's owner. It is
// watched only once the recording is finished: while recording, the
// players measure against what has been recorded so far, so the live edge
// would read as the end.
func (s *Service) notePlayback(userID, recordingID string, at time.Time, position, percent float64) error {
	defer s.lockRecording(recordingID)()
	rec, err := s.Get(recordingID)
	if errors.Is(err, ErrRecordingNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	watched := false
	switch rec.Status {
	case models.RecordingStatusCompleted, models.RecordingStatusFailed, models.RecordingStatusCancelled:
		watched = playedPercent(*rec, position, percent) >= watchedPercent
	}
	_, err = s.retention.NotePlayback(context.Background(), recordingID, userID, at, watched)
	return err
}

// playedPercent is how much of a finished recording position covers: of
// its recorded length when known (the players' own duration can be an
// estimate from when they started), else the player's percent.
func playedPercent(rec models.Recording, position, percent float64) float64 {
	if rec.ActualStartAt != nil && rec.ActualEndAt != nil && position > 0 {
		if length := rec.ActualEndAt.Sub(*rec.ActualStartAt).Seconds(); length > 0 {
			return position / length * 100
		}
	}
	return percent
}

// StorageUsage is the space recordings take (all, and the profile's when
// set), the free space where they are written and the limits.
func (s *Service) StorageUsage(profileID string) (models.RecordingStorage, error) {
	var rows []models.Recording
	var err error
	if s.retention != nil {
		rows, err = s.retention.ListRetentionCandidates(context.Background())
	} else {
		rows, err = s.repo.List(context.Background(), models.RecordingListFilter{IncludeAll: true})
	}
	if err != nil {
		return models.RecordingStorage{}, err
	}
	profileID = strings.TrimSpace(profileID)
	var usage models.RecordingStorage
	for _, rec := range rows {
		size := regularFileSize(rec.OutputPath)
		usage.UsedBytes += size
		if profileID != "" && rec.UserID == profileID {
			usage.ProfileUsedBytes += size
		}
	}
	usage.FreeBytes, usage.FreeKnown = s.freeSpace()
	limits := s.currentStorageLimits()
	usage.MaxBytes, usage.MinFreeBytes = limits.MaxBytes, limits.MinFreeBytes
	usage.DefaultKeep = s.DefaultKeep()
	s.retentionState.Lock()
	usage.ShortfallBytes, usage.FreeSpaceStuck = s.retentionState.shortfall, s.retentionState.freeStuck
	s.retentionState.Unlock()
	return usage, nil
}
