package playback

import (
	"context"
	"log"
	"strings"
	"time"

	"novastream/models"
)

// DeleteByUser removes all prequeue entries for a specific user.
func (s *PrequeueStore) DeleteByUser(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(userID) == "" {
		return
	}

	removed := 0
	for id, entry := range s.entries {
		if entry.UserID != userID {
			continue
		}
		if entry.cancelFunc != nil {
			entry.cancelFunc()
		}

		key := titleUserKey(entry.TitleID, entry.UserID, entry.SettingsScopeKey)
		if s.byTitleUser[key] == id {
			delete(s.byTitleUser, key)
		}
		s.removeStreamPathValidationsLocked(id)

		delete(s.entries, id)

		if s.useDB() {
			if err := s.repo.Delete(context.Background(), id); err != nil {
				log.Printf("[prequeue] Warning: failed to delete user entry %s from DB: %v", id, err)
			}
		}
		removed++
	}
	// Bumped even when nothing was queued: the user's ranking changed, and
	// picks kept outside the store must not be reused.
	s.generation.Add(1)

	if removed == 0 {
		return
	}

	s.saveToDisk()
	log.Printf("[prequeue] Cleared %d prequeue entries for user=%s", removed, userID)
}

// cleanupLoop periodically removes expired entries
func (s *PrequeueStore) cleanupLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		s.cleanup()
	}
}

// cleanup removes expired entries
func (s *PrequeueStore) cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	var toDelete []string

	for id, entry := range s.entries {
		if now.After(entry.ExpiresAt) {
			toDelete = append(toDelete, id)
		}
	}

	for _, id := range toDelete {
		entry := s.entries[id]
		if entry.cancelFunc != nil {
			entry.cancelFunc()
		}

		// Remove from secondary index
		key := titleUserKey(entry.TitleID, entry.UserID, entry.SettingsScopeKey)
		if s.byTitleUser[key] == id {
			delete(s.byTitleUser, key)
		}
		s.removeStreamPathValidationsLocked(id)

		delete(s.entries, id)
		log.Printf("[prequeue] Expired and removed prequeue %s", id)
	}
	if len(toDelete) > 0 {
		s.saveToDisk()
	}

	// Bulk-delete expired rows from DB (covers both in-memory and orphaned rows)
	if s.useDB() {
		if n, err := s.repo.DeleteExpired(context.Background()); err != nil {
			log.Printf("[prequeue] Warning: failed to delete expired DB rows: %v", err)
		} else if n > 0 {
			log.Printf("[prequeue] Cleaned up %d expired rows from database", n)
		}
	}
}

// ListAll returns all non-expired prequeue entries
func (s *PrequeueStore) ListAll() []*PrequeueEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	var result []*PrequeueEntry
	for _, entry := range s.entries {
		if now.Before(entry.ExpiresAt) {
			result = append(result, copyPrequeueEntryForRead(entry))
		}
	}
	return result
}

// ForceExpiry sets the ExpiresAt time for an entry, bypassing TTL auto-extension.
// Intended for testing.
func (s *PrequeueStore) ForceExpiry(id string, expiresAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, exists := s.entries[id]; exists {
		entry.ExpiresAt = expiresAt
	}
}

// ListExpired returns all entries whose TTL has elapsed (ready entries only).
// Used by prewarm to know which entries need re-resolving.
func (s *PrequeueStore) ListExpired() []*PrequeueEntry {
	return s.ListExpiringBefore(time.Now())
}

// ListExpiringBefore returns ready entries that need renewal before a deadline.
// Prewarm uses a look-ahead so cleanup cannot create a cold gap at expiry.
func (s *PrequeueStore) ListExpiringBefore(deadline time.Time) []*PrequeueEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*PrequeueEntry
	for _, entry := range s.entries {
		if entry.Status == PrequeueStatusReady && !entry.ExpiresAt.After(deadline) {
			result = append(result, copyPrequeueEntryForRead(entry))
		}
	}
	return result
}

// EpisodeReferencesMatch reports whether two episode references point at the same
// episode. Canonical identifiers and season-relative numbering take precedence;
// release absolute numbering remains a fallback for legacy anime references.
func EpisodeReferencesMatch(a, b *models.EpisodeReference) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !models.SameEpisodeNumbering(a.Numbering, b.Numbering) {
		return false
	}
	if a.SeasonNumber == b.SeasonNumber && a.EpisodeNumber == b.EpisodeNumber {
		return true
	}
	if a.EpisodeID != "" && b.EpisodeID != "" {
		return a.EpisodeID == b.EpisodeID
	}
	if a.TvdbID != "" && b.TvdbID != "" {
		return a.TvdbID == b.TvdbID
	}
	// A persisted prequeue may already carry canonical metadata while an older
	// client request still carries TVDB's provider absolute number. Do not let
	// that legacy value override a concrete, mismatched season/episode identity.
	if hasCanonicalEpisodeIdentity(a) || hasCanonicalEpisodeIdentity(b) {
		return false
	}
	if a.AbsoluteEpisodeNumber > 0 && b.AbsoluteEpisodeNumber > 0 {
		return a.AbsoluteEpisodeNumber == b.AbsoluteEpisodeNumber
	}
	if a.AbsoluteEpisodeNumber > 0 && b.AbsoluteEpisodeNumber == 0 {
		return a.AbsoluteEpisodeNumber == b.EpisodeNumber
	}
	if b.AbsoluteEpisodeNumber > 0 && a.AbsoluteEpisodeNumber == 0 {
		return b.AbsoluteEpisodeNumber == a.EpisodeNumber
	}
	return false
}

func hasCanonicalEpisodeIdentity(episode *models.EpisodeReference) bool {
	return episode != nil && (episode.EpisodeID != "" || episode.TvdbID != "")
}

// ToResponse converts an entry to a status response
func (e *PrequeueEntry) ToResponse() *PrequeueStatusResponse {
	serviceType := e.ServiceType
	debridProvider := e.DebridProvider
	if serviceType == "" {
		streamPath := strings.ToLower(strings.TrimSpace(e.StreamPath))
		if strings.HasPrefix(streamPath, "/debrid/") {
			serviceType = "debrid"
		} else if streamPath != "" {
			serviceType = "usenet"
		}
	}
	if serviceType == "debrid" && debridProvider == "" {
		debridProvider, _ = parseDebridStreamPath(e.StreamPath)
	}
	return &PrequeueStatusResponse{
		PrequeueID:               e.ID,
		Status:                   e.Status,
		UserID:                   e.UserID,
		TargetEpisode:            e.TargetEpisode,
		ProgressStage:            e.ProgressStage,
		ProgressDetail:           e.ProgressDetail,
		ProgressCurrent:          e.ProgressCurrent,
		ProgressCurrentMin:       e.ProgressCurrentMin,
		ProgressCurrentMax:       e.ProgressCurrentMax,
		ProgressTotal:            e.ProgressTotal,
		StreamPath:               e.StreamPath,
		LibraryCopy:              e.LibraryCopy,
		ServiceType:              serviceType,
		DebridProvider:           debridProvider,
		FileSize:                 e.FileSize,
		HealthStatus:             e.HealthStatus,
		HasDolbyVision:           e.HasDolbyVision,
		HasHDR10:                 e.HasHDR10,
		DolbyVisionProfile:       e.DolbyVisionProfile,
		DolbyVisionConfiguration: e.DolbyVisionConfiguration,
		NeedsAudioTranscode:      e.NeedsAudioTranscode,
		HLSSessionID:             e.HLSSessionID,
		HLSPlaylistURL:           e.HLSPlaylistURL,
		Duration:                 e.Duration,
		FrameRate:                e.FrameRate,
		SelectedAudioTrack:       e.SelectedAudioTrack,
		SelectedSubtitleTrack:    e.SelectedSubtitleTrack,
		TrackSelection:           e.TrackSelection,
		AudioTracks:              e.AudioTracks,
		SubtitleTracks:           e.SubtitleTracks,
		SubtitleSessions:         e.SubtitleSessions,
		PassthroughName:          e.PassthroughName,
		PassthroughDescription:   e.PassthroughDescription,
		ResultAttributes:         e.ResultAttributes,
		SelectedResult:           e.SelectedResult,
		SelectedResultIndex:      e.SelectedResultIndex,
		MigrationCandidates:      e.MigrationCandidates,
		Error:                    e.Error,
	}
}
