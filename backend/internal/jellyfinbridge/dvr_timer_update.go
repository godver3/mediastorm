package jellyfinbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// handleUpdateTimer applies a client's changes to a scheduled recording
// (jellyfin-web's recording editor: padding). The timer stays the same one,
// also when it belongs to a series. Of a running recording only the padding
// after it can change.
func (s *Server) handleUpdateTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	in, ok := decodeTimerRequest(w, r)
	if !ok {
		return
	}
	rec, found := s.recordingByCompactID(r.Context(), p, pathVar(r, "id"))
	if !found || s.deps.Handlers.RecordingUpdate == nil {
		writeError(w, http.StatusNotFound, "Timer not found")
		return
	}
	// Clients post the whole timer back: only what differs is a change.
	payload := map[string]any{"profileId": p.Profile.ID}
	if in.PrePaddingSeconds != nil && clampPadding(*in.PrePaddingSeconds) != rec.PaddingBeforeSeconds {
		payload["paddingBeforeSeconds"] = clampPadding(*in.PrePaddingSeconds)
	}
	if in.PostPaddingSeconds != nil && clampPadding(*in.PostPaddingSeconds) != rec.PaddingAfterSeconds {
		payload["paddingAfterSeconds"] = clampPadding(*in.PostPaddingSeconds)
	}
	if len(payload) == 1 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, _ := json.Marshal(payload)
	req := internalRequest(r.Context(), p, http.MethodPatch, "/api/live/recordings/"+url.PathEscape(rec.ID), body, map[string]string{"recordingID": rec.ID})
	if code, err := callJSON(s.deps.Handlers.RecordingUpdate, req, nil); err != nil {
		writeError(w, code, err.Error())
		return
	}
	s.kickDVREvents()
	w.WriteHeader(http.StatusNoContent)
}

// handleUpdateSeriesTimer applies a client's changes to a recording rule:
// padding, "new airings only" and how many recordings it keeps (KeepUpTo).
func (s *Server) handleUpdateSeriesTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	if !s.seriesTimerEditSupported(w, r, p) {
		return
	}
	in, ok := decodeTimerRequest(w, r)
	if !ok {
		return
	}
	rule, found := s.ruleByCompactID(r.Context(), p, pathVar(r, "id"))
	if !found || s.deps.Handlers.RecordingRuleUpdate == nil {
		writeError(w, http.StatusNotFound, "Series timer not found")
		return
	}
	body, _ := json.Marshal(ruleUpdate(p, in, rule))
	req := internalRequest(r.Context(), p, http.MethodPut, "/api/live/recording-rules/"+url.PathEscape(rule.ID), body, map[string]string{"ruleID": rule.ID})
	if code, err := callJSON(s.deps.Handlers.RecordingRuleUpdate, req, nil); err != nil {
		writeError(w, code, err.Error())
		return
	}
	s.kickDVREvents()
	w.WriteHeader(http.StatusNoContent)
}

// streamRunningRecording serves a direct player (Plezy, external players) a
// recording that is still being written. Read as a file it would end where
// the recording was when the player opened it, and streamed without a length
// the player (mpv) shows only what it has buffered and cannot seek. So it
// goes to mediastorm's recording stream in its "seekable=estimate" mode: a
// seekable file of the size the recording will probably reach, whose reads
// wait for the recording to catch up (handlers/recordings_growing_estimate.go).
// It reports false for anything but a running recording.
func (s *Server) streamRunningRecording(w http.ResponseWriter, r *http.Request, p *principal, sess *playSession) bool {
	if s.deps.Handlers.RecordingStream == nil {
		return false
	}
	rec, ok := s.recordingByCompactID(r.Context(), p, sess.Ref.Source)
	if !ok || rec.Status != models.RecordingStatusRunning {
		return false
	}
	forward(w, r, p, s.deps.Handlers.RecordingStream, "/api/live/recordings/"+url.PathEscape(rec.ID)+"/stream?seekable=estimate", map[string]string{"recordingID": rec.ID})
	return true
}

// recordingSegments are a recording's commercial breaks, found by comskip
// after the recording finished, as Jellyfin "Commercial" segments (clients
// offer to skip them, or skip them, per their segment settings).
func (s *Server) recordingSegments(ctx context.Context, p *principal, sess *playSession) (segments []dto.MediaSegmentDto, found bool) {
	segments = []dto.MediaSegmentDto{}
	if s.deps.RecordingCommercials == nil {
		return segments, true
	}
	rec, ok := s.recordingByCompactID(ctx, p, sess.Ref.Source)
	if !ok {
		return segments, false // maybe a passing lookup failure: not cached
	}
	for _, b := range s.deps.RecordingCommercials(rec.OutputPath) {
		segments = append(segments, dto.MediaSegmentDto{
			ID:         deriveID("segment", sess.ItemID+"/Commercial/"+strconv.FormatFloat(b.Start, 'f', 3, 64)),
			ItemID:     sess.ItemID,
			Type:       "Commercial",
			StartTicks: secondsToTicks(b.Start),
			EndTicks:   secondsToTicks(b.End),
		})
	}
	return segments, true
}

// ruleUpdate is a client's series timer settings as a recording rule change:
// padding and "new airings only".
func ruleUpdate(p *principal, in timerRequest, rule models.RecordingRule) models.UpdateRecordingRuleRequest {
	update := models.UpdateRecordingRuleRequest{ProfileID: p.Profile.ID, NewOnly: in.RecordNewOnly}
	if in.PrePaddingSeconds != nil {
		v := clampPadding(*in.PrePaddingSeconds)
		update.PaddingBeforeSeconds = &v
	}
	if in.PostPaddingSeconds != nil {
		v := clampPadding(*in.PostPaddingSeconds)
		update.PaddingAfterSeconds = &v
	}
	// Clients post back the KeepUpTo they were given with every edit (that
	// of the keep that applies, also the server default's), and it only says
	// "the latest N" or "all": a rule following the default, or kept by
	// days, until watched or until space is needed, changes only when the
	// value does, and then to that keep of its own.
	if in.KeepUpTo.set && max(in.KeepUpTo.value, 0) != keepUpTo(ruleKeep(rule)) {
		keep := keepFromKeepUpTo(in.KeepUpTo.value)
		update.Keep = &keep
	}
	return update
}
