package jellyfinbridge

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

// --- reporting -----------------------------------------------------------

type playbackReport struct {
	ItemID        string `json:"ItemId"`
	PlaySessionID string `json:"PlaySessionId"`
	MediaSourceID string `json:"MediaSourceId"`
	PositionTicks *int64 `json:"PositionTicks"`
	IsPaused      bool   `json:"IsPaused"`
	IsMuted       bool   `json:"IsMuted"`
	CanSeek       bool   `json:"CanSeek"`
	PlayMethod    string `json:"PlayMethod"`
	AudioIndex    *int   `json:"AudioStreamIndex"`
	SubtitleIndex *int   `json:"SubtitleStreamIndex"`
	EventName     string `json:"EventName"`
	Failed        bool   `json:"Failed"`
}

// reissueGrace is how long before a stop report a PlaybackInfo that handed
// the session out again still counts as racing it.
const reissueGrace = 5 * time.Second

func (s *Server) handlePlaybackReport(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		received := time.Now()
		p := principalFrom(r)
		var rep playbackReport
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&rep)
		if rep.ItemID == "" {
			rep.ItemID = queryValue(r, "ItemId")
		}
		if rep.PlaySessionID == "" {
			rep.PlaySessionID = queryValue(r, "PlaySessionId")
		}
		rep.ItemID = s.itemIDOf(rep.ItemID)
		if rep.PositionTicks == nil {
			if v := queryValue(r, "PositionTicks"); v != "" {
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					rep.PositionTicks = &n
				}
			}
		}
		sess, _ := s.plays.get(rep.PlaySessionID)
		if sess == nil && rep.PlaySessionID == "" && rep.ItemID != "" {
			sess, _ = s.plays.latestForItem(p.Profile.ID, normalizeID(rep.ItemID), p.Client.DeviceID, rep.MediaSourceID)
		}
		if sess != nil && sess.ProfileID != p.Profile.ID {
			sess = nil
		}
		if sess != nil && kind == "stopped" {
			// Ending the session comes first: on a track switch Android TV
			// reports the old playback stopped while it already asks
			// PlaybackInfo again, which hands out this same session; the two
			// requests race. A session handed out again just before or since
			// this report arrived lives on (unused, it idles out).
			s.plays.remove(sess.ID)
			sess.mu.Lock()
			reissued := sess.reissued.After(received.Add(-reissueGrace))
			sess.mu.Unlock()
			if reissued {
				s.plays.add(sess)
			} else {
				// A failure of a release being replaced is the source's (or
				// the bridge's own doing), not the copy's.
				if rep.Failed && !s.switchingFrom(sess) {
					s.noteCopyFailure(p, sess)
				}
				s.stopHLS(r.Context(), p, sess)
			}
		}
		if rep.PositionTicks != nil {
			s.recordProgress(r.Context(), p, normalizeID(rep.ItemID), sess, ticksToSeconds(*rep.PositionTicks), rep.IsPaused, kind == "stopped")
			s.noteRecordingResume(r.Context(), p, normalizeID(rep.ItemID), sess, ticksToSeconds(*rep.PositionTicks), kind == "stopped")
			if kind == "stopped" {
				s.invalidateUserState(p.Profile.ID)
				s.notifyUserData(r.Context(), p, normalizeID(rep.ItemID))
			}
		}
		if sess == nil && kind == "start" && trackLogs {
			log.Printf("[jellyfin-bridge] report start %s (%s): unknown play session %q; track picks are not learned", rep.ItemID, p.Client.Client, rep.PlaySessionID)
		}
		if sess != nil && kind != "stopped" {
			changed := trackLogs && sess.tracksChanged(rep)
			sess.mu.Lock()
			prev := sess.state
			sess.mu.Unlock()
			sess.recordState(rep)
			s.noteReportedTrouble(p, sess, rep, prev)
			audioOutcome, subtitleOutcome := "-", "-"
			if rep.AudioIndex != nil {
				audioOutcome = s.rememberAudio(p, sess, *rep.AudioIndex)
			}
			if rep.SubtitleIndex != nil {
				subtitleOutcome = s.rememberSubtitle(p, sess, *rep.SubtitleIndex)
			}
			if changed {
				sess.mu.Lock()
				status := sess.status
				sess.mu.Unlock()
				log.Printf("[jellyfin-bridge] report %s %s (%s): audio=%s subtitle=%s; audio memory: %s, subtitle memory: %s",
					kind, sess.ItemID, p.Client.Client, describeReported(status, rep.AudioIndex, true), describeReported(status, rep.SubtitleIndex, false), audioOutcome, subtitleOutcome)
			}
			s.keepAliveHLS(r.Context(), p, sess)
			if kind == "start" && sess.Ref.Kind == refEpisode {
				go s.prefetchNextEpisode(p, sess.ItemID)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// playingReportWindow is how recent a playback report must be for a play
// session to count as still playing.
const playingReportWindow = 2 * time.Minute

// playing reports whether the client is still playing the session. A
// PlaybackInfo during playback (a track switch, a seek) keeps its stream even
// after a ranking change, so the release does not change under the player.
func (sess *playSession) playing() bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.state != nil && time.Since(sess.state.At) < playingReportWindow
}

// recordState keeps the client's latest report. Progress reports repeat the
// whole state, but fields a client leaves out keep their previous value.
func (sess *playSession) recordState(rep playbackReport) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	st := playState{}
	if sess.state != nil {
		st = *sess.state
	}
	if rep.PlayMethod != "" {
		st.PlayMethod = rep.PlayMethod
	}
	if rep.MediaSourceID != "" {
		st.MediaSourceID = rep.MediaSourceID
	}
	if rep.PositionTicks != nil {
		st.PositionTicks = rep.PositionTicks
	}
	if rep.AudioIndex != nil {
		st.Audio = rep.AudioIndex
	}
	if rep.SubtitleIndex != nil {
		st.Subtitle = rep.SubtitleIndex
	}
	st.Paused, st.Muted, st.CanSeek, st.At = rep.IsPaused, rep.IsMuted, rep.CanSeek, time.Now()
	sess.state = &st
}

// recordProgress writes a progress heartbeat into mediastorm history (which
// also drives Trakt/Simkl/... scrobbling).
func (s *Server) recordProgress(ctx context.Context, p *principal, itemID string, sess *playSession, position float64, paused, ended bool) {
	ref, ok := s.ids.get(itemID)
	if !ok && sess != nil {
		ref, ok = sess.Ref, true
	}
	if ok && ref.Kind == refRecording {
		s.recordRecordingProgress(ctx, p, itemID, sess, ref, position)
		return
	}
	if s.deps.History == nil || !ok || (ref.Kind != refMovie && ref.Kind != refEpisode && ref.Kind != refLocal) {
		return
	}
	duration := s.progressDuration(ctx, p, itemID, sess)
	update := models.PlaybackProgressUpdate{
		Position:      position,
		Duration:      duration,
		Timestamp:     time.Now().UTC(),
		IsPaused:      paused,
		PlaybackEnded: ended,
	}
	switch ref.Kind {
	case refLocal:
		mediaType, id, ok := localProgressIdentity(ref)
		if !ok {
			return
		}
		update.MediaType, update.ItemID, update.ExternalIDs = mediaType, id, ref.Ctx.ExternalIDs
		if mediaType == "episode" {
			update.SeasonNumber, update.EpisodeNumber = ref.Ctx.Season, ref.Ctx.Episode
			update.SeriesName, update.EpisodeName = ref.Ctx.SeriesName, ref.Ctx.Name
		} else {
			update.MovieName, update.Year = ref.Ctx.Name, ref.Ctx.Year
		}
	case refMovie:
		t := titleFromRef(ref)
		update.MediaType, update.ItemID, update.MovieName, update.Year, update.ExternalIDs = "movie", t.source(), t.Name, t.Year, sourceExternalIDs(t)
		update.PosterURL = t.Poster
	case refEpisode:
		series := s.seriesWithArtwork(seriesInfoFromSeasonRef(ref))
		update.MediaType, update.ItemID = "episode", ref.Source
		update.SeasonNumber, update.EpisodeNumber = ref.Ctx.Season, ref.Ctx.Episode
		update.SeriesID, update.SeriesName, update.EpisodeName = series.source(), series.Name, ref.Ctx.Name
		update.ExternalIDs = sourceExternalIDs(series)
		update.PosterURL = series.Poster
	}
	if duration > 0 {
		update.PercentWatched = position / duration * 100
	}
	if !ended && s.deps.StopRequested != nil && s.deps.StopRequested(p.Profile.ID, update) {
		s.stopPlayback(ctx, p, itemID, sess)
	}
	if _, err := s.deps.History.UpdatePlaybackProgressContext(ctx, p.Profile.ID, update); err != nil {
		log.Printf("[jellyfin-bridge] progress for %s: %v", ref.Source, err)
	}
	if ref.Kind == refLocal && update.PercentWatched >= 90 { // as watched as the history counts it
		fileID, first := ref.Source, true
		if sess != nil {
			sess.mu.Lock()
			fileID = firstNonEmpty(sess.localFile, fileID)
			first, sess.alsoHeldMarked = !sess.alsoHeldMarked, true
			sess.mu.Unlock()
		}
		if first {
			s.markAlsoHeld(ctx, p, ref, fileID, true)
		}
	}
	s.invalidateUserState(p.Profile.ID)
}

// recordRecordingProgress tells mediastorm a profile is playing its own
// recording (for "keep until watched" rules: watched from 90 %). Recordings
// are not part of the watch history.
func (s *Server) recordRecordingProgress(ctx context.Context, p *principal, itemID string, sess *playSession, ref itemRef, position float64) {
	if s.deps.RecordingPlayback == nil || ref.Ctx.ProfileID != p.Profile.ID {
		return
	}
	percent := 0.0
	if duration := s.progressDuration(ctx, p, itemID, sess); duration > 0 {
		percent = position / duration * 100
	}
	s.deps.RecordingPlayback(p.Profile.ID, ref.Source, position, percent)
}

// progressDuration is the length a progress report is measured against: the
// playing stream's, else the one last measured for the item, else its
// runtime.
func (s *Server) progressDuration(ctx context.Context, p *principal, itemID string, sess *playSession) float64 {
	duration := 0.0
	if sess != nil {
		sess.mu.Lock()
		duration = sess.duration
		sess.mu.Unlock()
	}
	if duration <= 0 {
		// Reports without a live session (none sent, or it idled out) use
		// the length of the stream last played for this item.
		duration = s.knownDuration(p.Profile.ID, itemID)
	}
	// Only a measured length is remembered (items report it as their
	// runtime); metadata runtimes are whole minutes.
	s.rememberDuration(p.Profile.ID, itemID, duration)
	if duration <= 0 {
		if item, ok := s.itemByID(ctx, p, nil, itemID, false); ok && item.RunTimeTicks != nil {
			duration = ticksToSeconds(*item.RunTimeTicks)
		}
	}
	return duration
}

// reissueStopWindow is how long after PlaybackInfo handed a play session out
// again a second stop of its encodings spares the HLS sessions started since
// the first.
const reissueStopWindow = 2 * time.Minute

func (s *Server) handleStopEncodings(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	if sess, ok := s.plays.get(queryValue(r, "PlaySessionId")); ok && sess.ProfileID == p.Profile.ID {
		sess.mu.Lock()
		reissued, spared, firstStop := sess.reissued, sess.reissueSpared, sess.reissueStop
		recent := !reissued.IsZero() && !spared && time.Since(reissued) < reissueStopWindow
		if recent && firstStop.IsZero() {
			sess.reissueStop = time.Now()
		}
		sess.mu.Unlock()
		if recent && !firstStop.IsZero() {
			// jellyfin-web changes streams (a track switch, a retry after an
			// error) with a new PlaybackInfo, then stops the encodings of the
			// play session it had both before and after starting the new
			// URL. When PlaybackInfo handed out the same session, the second
			// stop would end the stream just started. That stop spares, once,
			// what started after the first one. (Android TV stops before
			// PlaybackInfo: that stop is a first one and ends everything.)
			if s.stopHLSCreatedBefore(r.Context(), p, sess, firstStop) > 0 {
				sess.mu.Lock()
				sess.reissueSpared = true
				sess.mu.Unlock()
			}
		} else {
			s.stopHLS(r.Context(), p, sess)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodePlaybackInfoRequest parses a PlaybackInfo body leniently: clients send
// numeric fields both as numbers and as strings (jellyfin-web sends
// "SubtitleStreamIndex":"-1"), which strict decoding rejects wholesale.
func decodePlaybackInfoRequest(body []byte) playbackInfoRequest {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		log.Printf("[jellyfin-bridge] PlaybackInfo body: %v", err)
		return playbackInfoRequest{}
	}
	field := func(name string) (json.RawMessage, bool) {
		for k, v := range raw {
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return nil, false
	}
	int64Field := func(name string) *int64 {
		v, ok := field(name)
		if !ok {
			return nil
		}
		s := strings.Trim(strings.TrimSpace(string(v)), `"`)
		if s == "" || s == "null" {
			return nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil
		}
		return &n
	}
	intField := func(name string) *int {
		if n := int64Field(name); n != nil {
			v := int(*n)
			return &v
		}
		return nil
	}
	boolField := func(name string) *bool {
		v, ok := field(name)
		if !ok {
			return nil
		}
		b, err := strconv.ParseBool(strings.Trim(strings.TrimSpace(string(v)), `"`))
		if err != nil {
			return nil
		}
		return &b
	}
	stringField := func(name string) string {
		v, ok := field(name)
		if !ok {
			return ""
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			return s
		}
		return ""
	}
	req := playbackInfoRequest{
		UserID:              stringField("UserId"),
		MaxStreamingBitrate: int64Field("MaxStreamingBitrate"),
		StartTimeTicks:      int64Field("StartTimeTicks"),
		AudioStreamIndex:    intField("AudioStreamIndex"),
		SubtitleStreamIndex: intField("SubtitleStreamIndex"),
		MediaSourceID:       stringField("MediaSourceId"),
		LiveStreamID:        stringField("LiveStreamId"),
		EnableDirectPlay:    boolField("EnableDirectPlay"),
		EnableDirectStream:  boolField("EnableDirectStream"),
		EnableTranscoding:   boolField("EnableTranscoding"),
		AllowVideoCopy:      boolField("AllowVideoStreamCopy"),
		AllowAudioCopy:      boolField("AllowAudioStreamCopy"),
		IsPlayback:          boolField("IsPlayback"),
	}
	if v, ok := field("SubtitleStreamIndex"); ok {
		req.subtitleQuoted = strings.HasPrefix(strings.TrimSpace(string(v)), `"`)
	}
	if v, ok := field("DeviceProfile"); ok {
		req.DeviceProfile = v
	}
	return req
}

// handlePlaybackPing keeps the caller's HLS sessions alive while paused
// (clients ping instead of sending progress when nothing changes).
func (s *Server) handlePlaybackPing(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	if sess, ok := s.plays.get(queryValue(r, "PlaySessionId")); ok && sess.ProfileID == p.Profile.ID {
		s.keepAliveHLS(r.Context(), p, sess)
	}
	w.WriteHeader(http.StatusNoContent)
}

func intOrDash(v *int) string {
	if v == nil {
		return "-"
	}
	return strconv.Itoa(*v)
}
