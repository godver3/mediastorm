package jellyfinbridge

import (
	"context"
	"net/http"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// --- recording filters -------------------------------------------------------

// recordingKind classifies a recording like a guide programme: by the guide's
// categories and episode number kept with it, its title and its length.
func recordingKind(rec models.Recording) programKind {
	prog := models.EPGProgram{Title: rec.Title, Start: rec.StartAt, Stop: rec.EndAt}
	if rec.Guide != nil {
		prog.Categories, prog.Episode = rec.Guide.Categories, rec.Guide.Episode
	}
	return classifyProgram(prog)
}

// recordingFilter is the part of a /LiveTv/Recordings query that narrows
// the recordings: the kind rows (Android TV's and jellyfin-web's "Movies",
// "Series", "Sports", "Kids", "News"), a series timer's recordings and a
// status.
func recordingFilter(r *http.Request) func(models.Recording, dto.BaseItemDto) bool {
	kinds := programParams(r)
	series := compactID(queryValue(r, "SeriesTimerId"))
	status := queryValue(r, "Status")
	return func(rec models.Recording, item dto.BaseItemDto) bool {
		return recordingKind(rec).matches(kinds) &&
			(series == "" || (rec.RuleID != "" && compactID(rec.RuleID) == series)) &&
			(status == "" || strings.EqualFold(status, item.Status))
	}
}

// --- resume position ---------------------------------------------------------

const liveStateRecording = "recording"

// Jellyfin's resume bounds: a playback stopped in the first 5 % or after
// 90 % leaves nothing to resume. A recording of unknown length (one still
// recording) resumes from a minute in.
const (
	recordingResumeMinPercent = 5
	recordingResumeMaxPercent = 90
	recordingResumeMinSeconds = 60
	// recordingResumeWriteInterval spaces out the writes of a playing
	// recording's position; the position at the stop is always kept.
	recordingResumeWriteInterval = time.Minute
)

// noteRecordingResume remembers where a profile stopped playing its
// recording, so clients offer to resume it. Played state and retention are
// mediastorm's (RecordingPlayback); the resume position is the bridge's.
func (s *Server) noteRecordingResume(ctx context.Context, p *principal, itemID string, sess *playSession, position float64, stopped bool) {
	ref, ok := s.ids.get(itemID)
	if !ok && sess != nil {
		ref, ok = sess.Ref, true
	}
	if !ok || ref.Kind != refRecording || ref.Ctx.ProfileID != p.Profile.ID {
		return
	}
	duration := 0.0
	if sess != nil {
		sess.mu.Lock()
		duration = sess.duration
		sess.mu.Unlock()
	}
	if sess == nil {
		// The play session is gone (it idled out): the recording's length.
		if rec, ok := s.recordingByCompactID(ctx, p, ref.Source); ok && rec.ActualStartAt != nil && rec.ActualEndAt != nil {
			duration = rec.ActualEndAt.Sub(*rec.ActualStartAt).Seconds()
		}
	}
	keep := position >= recordingResumeMinSeconds
	if duration > 0 {
		percent := position / duration * 100
		keep = percent >= recordingResumeMinPercent && percent <= recordingResumeMaxPercent
	}
	if !keep {
		s.liveStateDelete(p.Profile.ID, liveStateRecording, ref.Source)
		return
	}
	now := time.Now().UTC()
	if last, ok := s.liveStateGet(p.Profile.ID, liveStateRecording, ref.Source); ok && !stopped && now.Sub(last.At) < recordingResumeWriteInterval {
		return // progress reports come every few seconds: the stop counts
	}
	s.liveStateSet(p.Profile.ID, liveStateRecording, ref.Source, liveStateEntry{At: now, Position: position})
}

// withRecordingResume sets a recording item's resume position.
func (s *Server) withRecordingResume(p *principal, item *dto.BaseItemDto, rec models.Recording) {
	e, ok := s.liveStateGet(p.Profile.ID, liveStateRecording, rec.ID)
	if !ok || e.Position <= 0 || item.UserData == nil {
		return
	}
	item.UserData.PlaybackPositionTicks = secondsToTicks(e.Position)
	if item.RunTimeTicks != nil && *item.RunTimeTicks > 0 {
		percent := min(float64(item.UserData.PlaybackPositionTicks)/float64(*item.RunTimeTicks)*100, 100)
		item.UserData.PlayedPercentage = &percent
	}
}

// --- recording folders -------------------------------------------------------

// handleRecordingFolders answers /LiveTv/Recordings/Folders: the Recordings
// library, which jellyfin-web's Live TV page lists as a folder to browse.
func (s *Server) handleRecordingFolders(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	items := []dto.BaseItemDto{}
	for _, def := range s.visibleViewDefs(r, p) {
		if def.Key == viewRecordings {
			items = append(items, s.viewItem(p.Profile, def))
		}
	}
	writeJSON(w, http.StatusOK, dto.NewQueryResult(items, len(items), 0))
}
