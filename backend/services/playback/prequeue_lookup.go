package playback

import (
	"context"
	"errors"
	"log"
	"net"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
)

func (s *PrequeueStore) get(id string, forPlayback bool) (*PrequeueEntry, bool) {
	s.mu.RLock()

	entry, exists := s.entries[id]
	if !exists {
		s.mu.RUnlock()
		return nil, false
	}

	// Check if expired
	if time.Now().After(entry.ExpiresAt) {
		s.mu.RUnlock()
		return nil, false
	}

	entryCopy := copyPrequeueEntryForRead(entry)
	validator := s.streamPathValidator
	snapshot := readyValidationSnapshot{
		ID:                entryCopy.ID,
		TitleID:           entryCopy.TitleID,
		UserID:            entryCopy.UserID,
		Status:            entryCopy.Status,
		StreamPath:        entryCopy.StreamPath,
		RecentlyValidated: s.streamPathRecentlyValidatedLocked(id, entryCopy.StreamPath, time.Now(), validationTTLFor(entryCopy.StreamPath, forPlayback)),
	}
	s.mu.RUnlock()

	if !s.validateReadyEntry(snapshot, validator) {
		return nil, false
	}

	return entryCopy, true
}

// GetByTitleUser retrieves a prequeue entry by title+user
func (s *PrequeueStore) GetByTitleUser(titleID, userID string) (*PrequeueEntry, bool) {
	return s.GetByTitleUserScope(titleID, userID, DefaultPrequeueSettingsScopeKey)
}

// GetByTitleUserScope retrieves a prequeue entry by title+user+effective settings scope.
func (s *PrequeueStore) GetByTitleUserScope(titleID, userID, settingsScopeKey string) (*PrequeueEntry, bool) {
	return s.getByTitleUserScope(titleID, userID, settingsScopeKey, false)
}

// GetByTitleUserScopeForPlayback validates local media at the reuse boundary.
func (s *PrequeueStore) GetByTitleUserScopeForPlayback(titleID, userID, settingsScopeKey string) (*PrequeueEntry, bool) {
	return s.getByTitleUserScope(titleID, userID, settingsScopeKey, true)
}

func (s *PrequeueStore) getByTitleUserScope(titleID, userID, settingsScopeKey string, forPlayback bool) (*PrequeueEntry, bool) {
	s.mu.RLock()

	key := titleUserKey(titleID, userID, settingsScopeKey)
	id, exists := s.byTitleUser[key]
	s.mu.RUnlock()

	if !exists {
		return nil, false
	}

	return s.get(id, forPlayback)
}

func (s *PrequeueStore) validateReadyEntry(entry readyValidationSnapshot, validator StreamPathValidator) bool {
	if validator == nil || entry.Status != PrequeueStatusReady || strings.TrimSpace(entry.StreamPath) == "" {
		return true
	}
	if entry.RecentlyValidated {
		return true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := validator(ctx, entry.StreamPath); err != nil {
		if isTransientLocalProbeError(entry.StreamPath, err) {
			// A slow usenet segment or debrid lookup proves nothing about the
			// source. Keep the entry (unvalidated, so the next reuse probes
			// again); playback's own recovery handles a source that is really gone.
			log.Printf("[prequeue] Keeping ready entry %s for title=%s user=%s: source probe did not finish: %s",
				entry.ID, entry.TitleID, entry.UserID, requestsecurity.TextForLog(err.Error()))
			return true
		}
		log.Printf("[prequeue] Removing stale ready entry %s for title=%s user=%s path=%q: %s",
			entry.ID, entry.TitleID, entry.UserID, requestsecurity.URLForLog(entry.StreamPath), requestsecurity.TextForLog(err.Error()))
		s.mu.Lock()
		// A slow failed probe must not delete a newer manual selection.
		if current, ok := s.entries[entry.ID]; ok && current.Status == entry.Status && current.StreamPath == entry.StreamPath {
			s.deleteLocked(entry.ID)
		}
		s.mu.Unlock()
		return false
	}

	s.markStreamPathValidated(entry.ID, entry.StreamPath)
	return true
}

// isTransientLocalProbeError reports whether a failed probe of a prepared
// (non-URL) source only ran out of time rather than finding the source gone.
// Probes now run each time a prepared entry is reused, so treating a timeout
// as a missing source would discard working preparations. External URLs keep
// the old rule: any failure drops the entry.
func isTransientLocalProbeError(streamPath string, err error) bool {
	path := strings.TrimSpace(streamPath)
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func streamPathValidationKey(id, streamPath string) string {
	return id + "\x00" + strings.TrimSpace(streamPath)
}

// validationTTLFor returns how long a successful probe stays trusted. Reuse for
// playback rechecks prepared local sources after a short window; external URLs
// are probed by the handler itself, and status polling keeps the long cache.
func validationTTLFor(streamPath string, forPlayback bool) time.Duration {
	path := strings.TrimSpace(streamPath)
	if forPlayback && !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		return readyStreamPlaybackRevalidateAfter
	}
	return readyStreamValidationTTL
}

func (s *PrequeueStore) streamPathRecentlyValidatedLocked(id, streamPath string, now time.Time, ttl time.Duration) bool {
	if s.streamPathValidated == nil {
		return false
	}
	validatedAt, ok := s.streamPathValidated[streamPathValidationKey(id, streamPath)]
	return ok && now.Sub(validatedAt) < ttl
}

func (s *PrequeueStore) markStreamPathValidated(id, streamPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streamPathValidated == nil {
		s.streamPathValidated = make(map[string]time.Time)
	}
	s.streamPathValidated[streamPathValidationKey(id, streamPath)] = time.Now()
}

func (s *PrequeueStore) removeStreamPathValidationsLocked(id string) {
	for key := range s.streamPathValidated {
		if strings.HasPrefix(key, id+"\x00") {
			delete(s.streamPathValidated, key)
		}
	}
}

// Update updates a prequeue entry
func (s *PrequeueStore) Update(id string, updateFn func(*PrequeueEntry)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, exists := s.entries[id]
	if !exists {
		return false
	}

	oldValidationKey := streamPathValidationKey(id, entry.StreamPath)
	wasReady := entry.Status == PrequeueStatusReady
	updateFn(entry)
	if entry.Persistent {
		entry.Reason = ManualPrequeueReason
		entry.ExpiresAt = manualPrequeueExpiry
	}
	if streamPathValidationKey(id, entry.StreamPath) != oldValidationKey {
		delete(s.streamPathValidated, oldValidationKey)
	}

	// Extend TTL when status becomes ready (only if not already set further out)
	if entry.Status == PrequeueStatusReady {
		if strings.TrimSpace(entry.StreamPath) != "" && (!wasReady || streamPathValidationKey(id, entry.StreamPath) != oldValidationKey) {
			if s.streamPathValidated == nil {
				s.streamPathValidated = make(map[string]time.Time)
			}
			s.streamPathValidated[streamPathValidationKey(id, entry.StreamPath)] = time.Now()
		}
		// Only starting a newly ready stream earns a fresh TTL. Metadata and
		// scheduler updates must preserve its renewal deadline.
		if !wasReady {
			dynTTL := entry.DynamicTTL()
			if dynTTL <= 0 {
				dynTTL = s.defaultTTL
			}
			defaultExpiry := time.Now().Add(dynTTL)
			if entry.ExpiresAt.Before(defaultExpiry) {
				entry.ExpiresAt = defaultExpiry
			}
		}
		s.saveReadyEntry(entry)
	}

	return true
}

// UpdateWorker applies a background-worker update unless an explicit source
// replacement has taken ownership of the entry. This prevents a cancelled
// prequeue worker from overwriting a manual selection or migration while it is
// unwinding.
func (s *PrequeueStore) UpdateWorker(id string, updateFn func(*PrequeueEntry)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, exists := s.entries[id]
	if !exists || entry.MigrationAdopted {
		return false
	}

	oldValidationKey := streamPathValidationKey(id, entry.StreamPath)
	wasReady := entry.Status == PrequeueStatusReady
	updateFn(entry)
	if entry.Persistent {
		entry.Reason = ManualPrequeueReason
		entry.ExpiresAt = manualPrequeueExpiry
	}
	if streamPathValidationKey(id, entry.StreamPath) != oldValidationKey {
		delete(s.streamPathValidated, oldValidationKey)
	}

	if entry.Status == PrequeueStatusReady {
		if strings.TrimSpace(entry.StreamPath) != "" && (!wasReady || streamPathValidationKey(id, entry.StreamPath) != oldValidationKey) {
			if s.streamPathValidated == nil {
				s.streamPathValidated = make(map[string]time.Time)
			}
			s.streamPathValidated[streamPathValidationKey(id, entry.StreamPath)] = time.Now()
		}
		// Only starting a newly ready stream earns a fresh TTL. Metadata and
		// scheduler updates must preserve its renewal deadline.
		if !wasReady {
			dynTTL := entry.DynamicTTL()
			if dynTTL <= 0 {
				dynTTL = s.defaultTTL
			}
			defaultExpiry := time.Now().Add(dynTTL)
			if entry.ExpiresAt.Before(defaultExpiry) {
				entry.ExpiresAt = defaultExpiry
			}
		}
		s.saveReadyEntry(entry)
	}

	return true
}

// CancelWork stops any active resolver attached to an entry without removing
// the entry itself. The caller can then replace its payload in place.
func (s *PrequeueStore) CancelWork(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry, exists := s.entries[id]; exists && entry.cancelFunc != nil {
		entry.cancelFunc()
		entry.cancelFunc = nil
	}
}

// SetCancelFunc sets the cancel function for an entry
func (s *PrequeueStore) SetCancelFunc(id string, cancelFunc context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry, exists := s.entries[id]; exists {
		entry.cancelFunc = cancelFunc
	}
}

// Delete removes a prequeue entry
func (s *PrequeueStore) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.deleteLocked(id)
}

func (s *PrequeueStore) deleteLocked(id string) {
	entry, exists := s.entries[id]
	if !exists {
		return
	}

	// Cancel if still running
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

	// Remove from DB
	if s.useDB() {
		if err := s.repo.Delete(context.Background(), id); err != nil {
			log.Printf("[prequeue] Warning: failed to delete entry %s from DB: %v", id, err)
		}
	} else {
		s.saveToDisk()
	}
}

// DeleteByStreamPath removes ready entries that point at the given stream path.
func (s *PrequeueStore) DeleteByStreamPath(streamPath string) []DeletedPrequeueEntry {
	streamPath = strings.TrimSpace(streamPath)
	if streamPath == "" {
		return nil
	}
	normalizedStreamPath := normalizePrequeueStreamPath(streamPath)

	s.mu.Lock()
	defer s.mu.Unlock()

	var removed []DeletedPrequeueEntry
	for id, entry := range s.entries {
		if strings.TrimSpace(entry.StreamPath) != streamPath && normalizePrequeueStreamPath(entry.StreamPath) != normalizedStreamPath {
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

		removed = append(removed, DeletedPrequeueEntry{
			ID:         id,
			TitleID:    entry.TitleID,
			TitleName:  entry.TitleName,
			UserID:     entry.UserID,
			StreamPath: entry.StreamPath,
		})
		delete(s.entries, id)

		if s.useDB() {
			if err := s.repo.Delete(context.Background(), id); err != nil {
				log.Printf("[prequeue] Warning: failed to delete stream-path entry %s from DB: %v", id, err)
			}
		}
	}

	if len(removed) > 0 && !s.useDB() {
		s.saveToDisk()
	}

	return removed
}

func normalizePrequeueStreamPath(streamPath string) string {
	p := strings.TrimSpace(streamPath)
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimPrefix(p, "webdav/")
	return strings.TrimPrefix(p, "/")
}

// FindReadyByStreamPath locates the most recently created ready entry whose
// stream path matches (after the same normalization the delete path uses). It
// is the read-only counterpart to DeleteByStreamPath and is used to correlate
// ad-hoc HLS starts (POST /video/hls/start) back to the prequeue request so
// end-to-end latency can be measured.
func (s *PrequeueStore) FindReadyByStreamPath(streamPath string) (*PrequeueEntry, bool) {
	streamPath = strings.TrimSpace(streamPath)
	if streamPath == "" {
		return nil, false
	}
	normalized := normalizePrequeueStreamPath(streamPath)

	s.mu.RLock()
	defer s.mu.RUnlock()

	var best *PrequeueEntry
	for _, entry := range s.entries {
		if entry.Status != PrequeueStatusReady {
			continue
		}
		if strings.TrimSpace(entry.StreamPath) != streamPath && normalizePrequeueStreamPath(entry.StreamPath) != normalized {
			continue
		}
		if best == nil || entry.CreatedAt.After(best.CreatedAt) {
			best = copyPrequeueEntryForRead(entry)
		}
	}
	if best == nil {
		return nil, false
	}
	return best, true
}

// Generation changes whenever all entries or a user's entries are cleared,
// i.e. after a change to how releases rank (global or profile ranking and
// filtering settings, quality presets).
func (s *PrequeueStore) Generation() uint64 { return s.generation.Load() }

// DeleteAll removes all prequeue entries
func (s *PrequeueStore) DeleteAll() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for id, entry := range s.entries {
		if entry.cancelFunc != nil {
			entry.cancelFunc()
		}
		delete(s.entries, id)
	}
	s.byTitleUser = make(map[string]string)
	s.streamPathValidated = make(map[string]time.Time)
	s.generation.Add(1)
	if s.useDB() {
		// saveToDB only upserts, so rows must be removed explicitly or the
		// cleared prequeue returns after a restart.
		if repo, ok := s.repo.(interface{ DeleteAll(context.Context) error }); ok {
			if err := repo.DeleteAll(context.Background()); err != nil {
				log.Printf("[prequeue] Warning: failed to delete all entries from DB: %v", err)
			}
		}
	} else {
		s.saveToDisk()
	}
	log.Printf("[prequeue] Cleared all prequeue entries")
}
