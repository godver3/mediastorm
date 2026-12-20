package jellyfinbridge

import "time"

// streamFailure is the last error seen on a play session's stream.
type streamFailure struct {
	sess *playSession
	at   time.Time
}

// noteStreamFailure remembers that sess's stream failed: a segment answered
// with an error, the source broke or stalled. Unlike a stall it counts while
// the stream starts or restarts after a seek, where a failure alone switches
// nothing.
func (s *Server) noteStreamFailure(sess *playSession) {
	s.streamFailures.Store(migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID), streamFailure{sess: sess, at: time.Now()})
}

// failedStream returns the play session of the item on the caller's device
// whose stream failed within migrationTroubleFresh, unless a newer play
// session replaced it.
func (s *Server) failedStream(p *principal, itemID string) (*playSession, bool) {
	v, ok := s.streamFailures.Load(migrationKey(p.Profile.ID, p.Client.DeviceID, itemID))
	if !ok {
		return nil, false
	}
	failure := v.(streamFailure)
	if time.Since(failure.at) > migrationTroubleFresh {
		return nil, false
	}
	if cur, ok := s.plays.latestForItem(p.Profile.ID, itemID, p.Client.DeviceID, ""); ok && cur != failure.sess {
		return nil, false
	}
	return failure.sess, true
}

// canSwitch says whether sess's release may still be replaced.
func (s *Server) canSwitch(sess *playSession) bool {
	if !s.migratable(sess) {
		return false
	}
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	rec := s.migrationLocked(migrationKey(sess.ProfileID, sess.DeviceID, sess.ItemID))
	return rec == nil || rec.switchesLeft()
}

// failedStreamRetry handles a client that disallows stream copy right after
// its stream failed on the bridge's side. jellyfin-web retries that way
// twice and then gives up, so a source that breaks while the stream starts
// or after a seek (no stall yet, nothing being prepared) would never be
// switched. The retry makes the failure a broken source: PlaybackInfo waits
// for a replacement, and the copy fallback is ignored (sourceTroubleRetry).
func (s *Server) failedStreamRetry(p *principal, itemID string, req *playbackInfoRequest) {
	if (req.AllowVideoCopy == nil || *req.AllowVideoCopy) && (req.AllowAudioCopy == nil || *req.AllowAudioCopy) {
		return
	}
	sess, ok := s.failedStream(p, itemID)
	if !ok || !s.canSwitch(sess) {
		return
	}
	s.streamFailures.Delete(migrationKey(p.Profile.ID, p.Client.DeviceID, itemID))
	s.noteSourceTrouble(sess, "stream failed and the client retried", true)
}

// --- handing over -----------------------------------------------------------
