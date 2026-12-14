package jellyfinbridge

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

// adoptAutoPick makes the automatic pick of the item (for this device and
// preset) the replacement, so playing it again does not go back to the
// failed release.
func (s *Server) adoptAutoPick(p *principal, itemID, presetID string, status *playback.PrequeueStatusResponse, probe *mediaProbe) {
	key := deviceKey(p) + "|" + itemID + "|" + presetID
	s.autoPicks.mu.Lock()
	defer s.autoPicks.mu.Unlock()
	if _, ok := s.autoPicks.byKey[key]; !ok {
		return
	}
	done := make(chan struct{})
	close(done)
	published := *status
	s.autoPicks.byKey[key] = &autoPick{done: done, status: &published, probe: probe, at: time.Now(), gen: s.rankingGeneration()}
}

// adoptMigration tells mediastorm's prequeue about the switch, as its own
// players do: a later reuse of the prequeue plays the replacement, and the
// switched-to release counts for Prefer Same Release. A prequeue mediastorm
// dropped for the failed path (the usual case for a content failure) has
// nothing to adopt.
func (s *Server) adoptMigration(p *principal, prequeueID string, r release, status *playback.PrequeueStatusResponse) {
	if s.deps.Handlers.AdoptMigration == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var result models.NZBResult
	_ = json.Unmarshal(r.Result, &result)
	body, _ := json.Marshal(map[string]any{"streamPath": status.StreamPath, "result": result, "fileSize": status.FileSize})
	req := internalRequest(ctx, p, http.MethodPost, "/api/playback/prequeue/"+prequeueID+"/adopt-migration", body, map[string]string{"prequeueID": prequeueID})
	code, err := callJSON(s.deps.Handlers.AdoptMigration, req, nil)
	switch {
	case err == nil:
	case code == http.StatusNotFound:
		if trackLogs {
			log.Printf("[jellyfin-bridge] switch: prequeue %s is gone; nothing to adopt %q into", prequeueID, r.Title)
		}
	default:
		log.Printf("[jellyfin-bridge] switch: adopting %q into prequeue %s: %v", r.Title, prequeueID, err)
	}
}

// --- track mapping ------------------------------------------------------------

// trackDesc describes an audio or subtitle track for matching across releases.
type trackDesc struct {
	index      int
	lang       string
	codec      string
	channels   int
	forced     bool
	bitmap     bool
	commentary bool
}

func isCommentary(title string) bool {
	return strings.Contains(strings.ToLower(title), "commentary")
}

func audioTrackDescs(status *playback.PrequeueStatusResponse, probe *mediaProbe) []trackDesc {
	if status == nil {
		return nil
	}
	out := make([]trackDesc, 0, len(status.AudioTracks))
	for _, a := range status.AudioTracks {
		d := trackDesc{index: a.Index, lang: trackLanguage(a.Language), codec: strings.ToLower(a.Codec), commentary: isCommentary(a.Title)}
		if probe != nil {
			for _, pa := range probe.AudioStreams {
				if pa.Index == a.Index {
					d.channels = pa.Channels
				}
			}
		}
		out = append(out, d)
	}
	return out
}

func subtitleTrackDescs(status *playback.PrequeueStatusResponse) []trackDesc {
	if status == nil {
		return nil
	}
	out := make([]trackDesc, 0, len(status.SubtitleTracks))
	for _, sub := range status.SubtitleTracks {
		out = append(out, trackDesc{index: subtitleTrackIndex(sub), lang: trackLanguage(sub.Language), codec: strings.ToLower(sub.Codec),
			forced: sub.Forced, bitmap: sub.IsBitmap, commentary: isCommentary(sub.Title)})
	}
	return out
}

// mapTrack finds the track of to that matches track idx of from: the same
// language first, then forced and commentary alike, then (audio) the
// closest channel count and the same codec, (subtitles) text or bitmap
// alike. -1 (off) stays -1. false: no match, the new release's default
// applies.
func mapTrack(from, to []trackDesc, idx int) (int, bool) {
	if idx < 0 {
		return -1, true
	}
	var src *trackDesc
	for i := range from {
		if from[i].index == idx {
			src = &from[i]
			break
		}
	}
	if src == nil || len(to) == 0 {
		return 0, false
	}
	best, bestScore := -1, math.MinInt
	for _, c := range to {
		if src.lang != "" && src.lang != "und" && c.lang != src.lang {
			continue
		}
		score := 0
		if c.forced == src.forced {
			score += 1000
		}
		if c.commentary == src.commentary {
			score += 1000
		}
		if c.bitmap == src.bitmap {
			score += 100
		}
		if src.channels > 0 && c.channels > 0 {
			score -= 10 * absInt(c.channels-src.channels)
		}
		if c.codec == src.codec {
			score += 5
		}
		if score > bestScore {
			best, bestScore = c.index, score
		}
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// --- direct streams -------------------------------------------------------------

// trackDirectStream registers a running direct stream of the session so a
// switch can cut it; the returned func unregisters it.
func (sess *playSession) trackDirectStream(cancel context.CancelFunc) func() {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.direct == nil {
		sess.direct = map[int]context.CancelFunc{}
	}
	sess.directSeq++
	id := sess.directSeq
	sess.direct[id] = cancel
	sess.directAt = time.Now()
	return func() {
		sess.mu.Lock()
		delete(sess.direct, id)
		sess.directAt = time.Now()
		sess.mu.Unlock()
	}
}

// cancelDirectStreams cuts the session's running direct streams.
func (s *Server) cancelDirectStreams(sess *playSession) {
	sess.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(sess.direct))
	for _, cancel := range sess.direct {
		cancels = append(cancels, cancel)
	}
	sess.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// reportsWhilePlaying says whether the client reports progress every few
// seconds while (and only while) it plays, so its silence means buffering:
// Android TV.
func reportsWhilePlaying(p *principal) bool {
	return p != nil && strings.Contains(strings.ToLower(p.Client.Client), "android tv")
}

// retriesViaPlaybackInfo says whether the client answers a failed stream by
// asking PlaybackInfo again: jellyfin-web (changeStream) and Android TV.
// Other players retry the same URL or stop, so failing their stream would
// only cut playback.
func retriesViaPlaybackInfo(p *principal) bool {
	if p == nil {
		return false
	}
	c := strings.ToLower(p.Client.Client)
	return strings.Contains(c, "jellyfin web") || strings.Contains(c, "android tv")
}

// watchDirectStream checks a running direct stream every few seconds: for a
// broken source, for the stream tracker's recommendation while a client that
// reports while playing has gone quiet, and cuts the stream once a
// replacement is ready.
func (s *Server) watchDirectStream(ctx context.Context, sess *playSession, status *playback.PrequeueStatusResponse) {
	ticker := time.NewTicker(directWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !s.migratable(sess) {
			continue
		}
		s.checkSourceTrouble(sess, "")
		sess.mu.Lock()
		state, owner := sess.state, sess.owner
		sess.mu.Unlock()
		if s.deps.MigrationRequested != nil && reportsWhilePlaying(owner) && state != nil && !state.Paused && state.PositionTicks != nil && time.Since(state.At) >= directReportSilence {
			s.askTracker(sess, status, ticksToSeconds(*state.PositionTicks), false, true)
		}
		if s.cutoverReady(sess) {
			s.cancelDirectStreams(sess)
			return
		}
	}
}

// timingWriter notes the status and the time of the first byte of a
// forwarded response.
type timingWriter struct {
	http.ResponseWriter
	status    int
	firstByte time.Time
}

func (w *timingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status, w.firstByte = code, time.Now()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *timingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status, w.firstByte = http.StatusOK, time.Now()
	}
	return w.ResponseWriter.Write(b)
}

func (w *timingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
