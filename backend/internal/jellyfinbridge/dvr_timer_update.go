package jellyfinbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// handleUpdateTimer applies a client's changes to a scheduled recording
// (jellyfin-web's recording editor: padding). mediastorm recordings cannot
// be edited, so a pending one is replaced; a running one cannot change.
func (s *Server) handleUpdateTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	in, ok := decodeTimerRequest(w, r)
	if !ok {
		return
	}
	rec, found := s.recordingByCompactID(r.Context(), p, pathVar(r, "id"))
	if !found {
		writeError(w, http.StatusNotFound, "Timer not found")
		return
	}
	before, after := rec.PaddingBeforeSeconds, rec.PaddingAfterSeconds
	if in.PrePaddingSeconds != nil {
		before = clampPadding(*in.PrePaddingSeconds)
	}
	if in.PostPaddingSeconds != nil {
		after = clampPadding(*in.PostPaddingSeconds)
	}
	if before == rec.PaddingBeforeSeconds && after == rec.PaddingAfterSeconds {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if rec.Status != models.RecordingStatusPending {
		writeError(w, http.StatusBadRequest, "A recording that has started cannot be changed")
		return
	}
	// Neither the recording nor its replacement may start while they are
	// swapped: both would write the same file, and undoing a started
	// replacement could remove the file the original is writing.
	earliest := rec.StartAt.Add(-time.Duration(max(before, rec.PaddingBeforeSeconds)) * time.Second)
	if time.Until(earliest) < timerEditMargin {
		writeError(w, http.StatusBadRequest, "This recording starts too soon to be changed")
		return
	}
	if rec.RuleID != "" {
		// A replacement would no longer belong to the rule (and the rule
		// would not schedule this airing again): change the series.
		writeError(w, http.StatusBadRequest, "This recording belongs to a series recording; change the series instead")
		return
	}
	ch, ok := s.channelOf(r.Context(), p, rec.ChannelID, rec.TvgID)
	if !ok {
		writeError(w, http.StatusNotFound, "Channel not available")
		return
	}
	// The replacement is created first and the old one cancelled after, so a
	// failure never leaves the airing without a recording; a client hanging
	// up halfway does not stop the swap.
	ctx := context.WithoutCancel(r.Context())
	payload := map[string]any{
		"profileId": p.Profile.ID, "channelId": ch.ID, "tvgId": ch.TvgID, "channelName": ch.Name,
		"title": rec.Title, "description": rec.Description, "sourceUrl": ch.URL,
		"start": rec.StartAt.UTC().Format(time.RFC3339), "stop": rec.EndAt.UTC().Format(time.RFC3339),
		"paddingBeforeSeconds": before, "paddingAfterSeconds": after,
	}
	body, _ := json.Marshal(payload)
	var created models.Recording
	if code, err := callJSON(s.deps.Handlers.RecordingCreateEPG, internalRequest(ctx, p, http.MethodPost, "/api/live/recordings/epg", body, nil), &created); err != nil {
		writeError(w, code, err.Error())
		return
	}
	// Still pending? Pre-padding may have started it meanwhile.
	current, found := s.recordingByCompactID(ctx, p, rec.ID)
	cancelReq := internalRequest(ctx, p, http.MethodPost, "/api/live/recordings/"+url.PathEscape(rec.ID)+"/cancel", nil, map[string]string{"recordingID": rec.ID})
	if !found || current.Status != models.RecordingStatusPending {
		s.dropRecording(ctx, p, created.ID)
		writeError(w, http.StatusBadRequest, "A recording that has started cannot be changed")
		return
	}
	if code, err := callJSON(s.deps.Handlers.RecordingCancel, cancelReq, nil); err != nil {
		s.dropRecording(ctx, p, created.ID)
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
