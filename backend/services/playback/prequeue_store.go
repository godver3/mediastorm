package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"novastream/models"
)

// parseDebridStreamPath extracts provider and torrentID from a debrid stream path.
// Format: /debrid/{provider}/{torrentID}/...
func parseDebridStreamPath(path string) (provider, torrentID string) {
	trimmed := strings.TrimPrefix(path, "/debrid/")
	if trimmed == path {
		return "", "" // not a debrid path
	}
	parts := strings.SplitN(trimmed, "/", 3)
	if len(parts) < 2 {
		return "", ""
	}
	return parts[0], parts[1]
}

// loadFromDisk restores ready entries from disk (or from DB when useDB)
func (s *PrequeueStore) loadFromDisk(ctx context.Context) error {
	if s.useDB() {
		return s.loadFromDB(ctx)
	}

	started := time.Now()
	log.Printf("[prequeue] Persisted restore started source=disk")

	file, err := os.Open(s.storagePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()

	var stored []*PrequeueEntry
	if err := json.NewDecoder(file).Decode(&stored); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	restored := 0
	for _, e := range stored {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.Reason == ManualPrequeueReason {
			e.Persistent = true
			e.ExpiresAt = manualPrequeueExpiry
		}
		if now.After(e.ExpiresAt) || e.Status != PrequeueStatusReady || e.StreamPath == "" {
			continue
		}
		s.entries[e.ID] = e
		key := titleUserKey(e.TitleID, e.UserID, e.SettingsScopeKey)
		s.byTitleUser[key] = e.ID
		restored++
	}
	if restored > 0 {
		log.Printf("[prequeue] Restored %d ready entries from disk", restored)
	}
	log.Printf("[prequeue] Persisted restore completed source=disk rows=%d duration=%s", restored, time.Since(started))
	return nil
}

// loadFromDB restores ready entries from PostgreSQL.
func (s *PrequeueStore) loadFromDB(parent context.Context) error {
	started := time.Now()
	log.Printf("[prequeue] Persisted restore started source=database timeout=%s", persistedPrequeueOperationTimeout)

	queryStarted := time.Now()
	ctx, cancel := context.WithTimeout(parent, persistedPrequeueOperationTimeout)
	blobs, err := s.repo.List(ctx)
	cancel()
	if err != nil {
		log.Printf("[prequeue] Persisted restore query failed duration=%s: %v", time.Since(queryStarted), err)
		return fmt.Errorf("load prequeue from db: %w", err)
	}
	var payloadBytes int
	for _, data := range blobs {
		payloadBytes += len(data)
	}
	log.Printf("[prequeue] Persisted restore query completed rows=%d payload_bytes=%d duration=%s", len(blobs), payloadBytes, time.Since(queryStarted))

	decodeStarted := time.Now()
	s.mu.Lock()

	now := time.Now()
	restored := 0
	// Track entries loaded in this pass separately from entries created after
	// the listener opened.
	restoredIDs := make(map[string]bool)
	var supersededIDs []string

	for _, data := range blobs {
		if err := parent.Err(); err != nil {
			s.mu.Unlock()
			return err
		}
		var e PrequeueEntry
		if err := json.Unmarshal(data, &e); err != nil {
			log.Printf("[prequeue] Warning: failed to unmarshal DB entry: %v", err)
			continue
		}
		if e.Reason == ManualPrequeueReason {
			e.Persistent = true
			e.ExpiresAt = manualPrequeueExpiry
		}
		if now.After(e.ExpiresAt) || e.Status != PrequeueStatusReady || e.StreamPath == "" {
			continue
		}

		key := titleUserKey(e.TitleID, e.UserID, e.SettingsScopeKey)
		// A request may have created a newer in-memory entry after the HTTP
		// listener opened but before this background restore completed.
		if currentID, exists := s.byTitleUser[key]; exists && currentID != e.ID {
			if current, ok := s.entries[currentID]; ok && !current.CreatedAt.Before(e.CreatedAt) {
				supersededIDs = append(supersededIDs, e.ID)
				continue
			}
		}
		// If we already have an entry for this title+user, the new one (later in created_at order) supersedes it
		previousWasRestored := false
		if prevID, exists := s.byTitleUser[key]; exists {
			previousWasRestored = restoredIDs[prevID]
			delete(s.entries, prevID)
			delete(restoredIDs, prevID)
			supersededIDs = append(supersededIDs, prevID)
		}

		s.entries[e.ID] = &e
		s.byTitleUser[key] = e.ID
		restoredIDs[e.ID] = true
		if !previousWasRestored {
			restored++
		}
	}
	s.mu.Unlock()
	log.Printf("[prequeue] Persisted restore decode completed restored=%d superseded=%d duration=%s", restored, len(supersededIDs), time.Since(decodeStarted))

	// Delete superseded duplicates from DB
	if len(supersededIDs) > 0 {
		for _, id := range supersededIDs {
			deleteCtx, deleteCancel := context.WithTimeout(parent, persistedPrequeueOperationTimeout)
			err := s.repo.Delete(deleteCtx, id)
			deleteCancel()
			if err != nil {
				log.Printf("[prequeue] Warning: failed to delete superseded DB entry %s: %v", id, err)
			}
		}
		log.Printf("[prequeue] Removed %d superseded duplicate entries from database", len(supersededIDs))
	}

	if restored > 0 {
		log.Printf("[prequeue] Restored %d ready entries from database", restored)
	}
	log.Printf("[prequeue] Persisted restore completed source=database rows=%d payload_bytes=%d duration=%s", restored, payloadBytes, time.Since(started))
	return nil
}

// CleanupExpiredPersisted removes expired database rows independently of the
// restore path. It is safe to run after the listener is accepting requests.
func (s *PrequeueStore) CleanupExpiredPersisted(parent context.Context) {
	if !s.useDB() {
		return
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(parent, persistedPrequeueOperationTimeout)
	n, err := s.repo.DeleteExpired(ctx)
	cancel()
	if err != nil {
		log.Printf("[prequeue] Warning: expired-row cleanup failed after %s: %v", time.Since(started), err)
		return
	}
	log.Printf("[prequeue] Expired-row cleanup completed rows=%d duration=%s", n, time.Since(started))
}

// saveToDisk persists all ready entries to disk (or DB when useDB). Caller must hold s.mu.
func (s *PrequeueStore) saveToDisk() {
	if s.useDB() {
		s.saveToDB()
		return
	}

	if s.storagePath == "" {
		return
	}

	now := time.Now()
	var items []*PrequeueEntry
	for _, e := range s.entries {
		if e.Status == PrequeueStatusReady && e.StreamPath != "" && now.Before(e.ExpiresAt) {
			items = append(items, e)
		}
	}

	tmp := s.storagePath + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		log.Printf("[prequeue] Warning: failed to create temp file for persistence: %v", err)
		return
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(items); err != nil {
		file.Close()
		os.Remove(tmp)
		log.Printf("[prequeue] Warning: failed to encode prequeue entries: %v", err)
		return
	}
	file.Close()
	if err := os.Rename(tmp, s.storagePath); err != nil {
		log.Printf("[prequeue] Warning: failed to persist prequeue entries: %v", err)
	}
}

// saveToDB persists all ready entries to PostgreSQL. Caller must hold s.mu.
func (s *PrequeueStore) saveToDB() {
	now := time.Now()

	for _, e := range s.entries {
		if e.Status != PrequeueStatusReady || e.StreamPath == "" || now.After(e.ExpiresAt) {
			continue
		}
		s.saveEntryToDB(e)
	}
}

// saveReadyEntry persists the entry that just became ready. PostgreSQL stores
// entries independently, so rewriting the full in-memory collection here only
// adds serialization, network, and JSONB write amplification. File-backed
// persistence still writes a complete snapshot.
func (s *PrequeueStore) saveReadyEntry(entry *PrequeueEntry) {
	if s.useDB() {
		s.saveEntryToDB(entry)
		return
	}
	s.saveToDisk()
}

func (s *PrequeueStore) saveEntryToDB(entry *PrequeueEntry) {
	if entry == nil || !s.useDB() {
		return
	}
	data, err := json.Marshal(entry)
	if err != nil {
		log.Printf("[prequeue] Warning: failed to marshal entry %s for DB: %v", entry.ID, err)
		return
	}
	if err := s.repo.Upsert(
		context.Background(),
		entry.ID,
		entry.TitleID,
		entry.UserID,
		string(entry.Status),
		data,
		entry.ExpiresAt,
	); err != nil {
		log.Printf("[prequeue] Warning: failed to upsert entry %s to DB: %v", entry.ID, err)
	}
}

// prequeueIDSeq keeps IDs unique when two entries are created within one
// clock tick (Windows timers are coarse enough for that to happen).
var prequeueIDSeq atomic.Uint64

// generateID creates a unique prequeue ID.
func generateID() string {
	return fmt.Sprintf("pq_%d_%d", time.Now().UnixNano(), prequeueIDSeq.Add(1))
}

// titleUserKey creates a key for the secondary index
const DefaultPrequeueSettingsScopeKey = "global"

func normalizeSettingsScopeKey(scopeKey string) string {
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" {
		return DefaultPrequeueSettingsScopeKey
	}
	return scopeKey
}

// titleUserKey creates a key for the secondary index.
func titleUserKey(titleID, userID, settingsScopeKey string) string {
	return fmt.Sprintf("%s:%s:%s", titleID, userID, normalizeSettingsScopeKey(settingsScopeKey))
}

// Create creates a new prequeue entry and returns its ID
// If an entry already exists for this title+user, it's cancelled and replaced
// reason should be "details" (details page prequeue) or "next_episode" (auto-queue for next episode)
func (s *PrequeueStore) Create(titleID, titleName, userID, mediaType string, year int, targetEpisode *models.EpisodeReference, reason string) (*PrequeueEntry, bool) {
	return s.CreateScoped(titleID, titleName, userID, mediaType, year, targetEpisode, reason, DefaultPrequeueSettingsScopeKey)
}

// IsPrequeueInProgress reports whether status is a non-terminal resolve state.
func IsPrequeueInProgress(status PrequeueStatus) bool {
	switch status {
	case PrequeueStatusQueued, PrequeueStatusSearching, PrequeueStatusResolving, PrequeueStatusProbing:
		return true
	default:
		return false
	}
}

// CreateScoped creates a prequeue entry for a specific effective settings scope.
func (s *PrequeueStore) CreateScoped(titleID, titleName, userID, mediaType string, year int, targetEpisode *models.EpisodeReference, reason, settingsScopeKey string) (*PrequeueEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createScopedLocked(titleID, titleName, userID, mediaType, year, targetEpisode, reason, settingsScopeKey)
}

// CreateScopedUnlessInProgress is CreateScoped for background callers
// (prewarm): instead of cancelling and replacing an entry for the same key that
// is still resolving — typically a details-page prequeue the client is polling
// — it leaves that entry alone and returns it with ErrPrequeueInProgress.
func (s *PrequeueStore) CreateScopedUnlessInProgress(titleID, titleName, userID, mediaType string, year int, targetEpisode *models.EpisodeReference, reason, settingsScopeKey string) (*PrequeueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := titleUserKey(titleID, userID, normalizeSettingsScopeKey(settingsScopeKey))
	if existingID, ok := s.byTitleUser[key]; ok {
		if existing, ok := s.entries[existingID]; ok &&
			IsPrequeueInProgress(existing.Status) && time.Now().Before(existing.ExpiresAt) {
			return copyPrequeueEntryForRead(existing), ErrPrequeueInProgress
		}
	}
	entry, _ := s.createScopedLocked(titleID, titleName, userID, mediaType, year, targetEpisode, reason, settingsScopeKey)
	return entry, nil
}

func (s *PrequeueStore) createScopedLocked(titleID, titleName, userID, mediaType string, year int, targetEpisode *models.EpisodeReference, reason, settingsScopeKey string) (*PrequeueEntry, bool) {
	settingsScopeKey = normalizeSettingsScopeKey(settingsScopeKey)
	key := titleUserKey(titleID, userID, settingsScopeKey)
	preservePersistent := false

	// Check if there's an existing entry for this title+user
	if existingID, exists := s.byTitleUser[key]; exists {
		if existing, ok := s.entries[existingID]; ok {
			preservePersistent = existing.Persistent || existing.Reason == ManualPrequeueReason
			// Cancel the existing prequeue
			if existing.cancelFunc != nil {
				existing.cancelFunc()
			}
			// Remove old entry from memory and DB
			delete(s.entries, existingID)
			if s.useDB() {
				if err := s.repo.Delete(context.Background(), existingID); err != nil {
					log.Printf("[prequeue] Warning: failed to delete old DB entry %s: %v", existingID, err)
				}
			}
			log.Printf("[prequeue] Replaced existing prequeue %s for title=%s user=%s scope=%s", existingID, titleID, userID, settingsScopeKey)
		}
	}

	// Create new entry
	id := generateID()
	// Default reason to "details" if not specified
	if reason == "" {
		reason = "details"
	}
	if preservePersistent {
		reason = ManualPrequeueReason
	}
	entry := &PrequeueEntry{
		ID:                    id,
		TitleID:               titleID,
		TitleName:             titleName,
		Year:                  year,
		UserID:                userID,
		SettingsScopeKey:      settingsScopeKey,
		MediaType:             mediaType,
		TargetEpisode:         targetEpisode,
		Reason:                reason,
		Persistent:            reason == ManualPrequeueReason,
		Status:                PrequeueStatusQueued,
		ProgressStage:         "queued",
		SelectedAudioTrack:    -1, // Default: use all/default
		SelectedSubtitleTrack: -1, // Default: none
		CreatedAt:             time.Now(),
	}
	// Use dynamic TTL based on air date; fall back to store default
	dynTTL := entry.DynamicTTL()
	if dynTTL <= 0 {
		dynTTL = s.defaultTTL
	}
	entry.ExpiresAt = time.Now().Add(dynTTL)
	if entry.Persistent {
		entry.ExpiresAt = manualPrequeueExpiry
	}

	s.entries[id] = entry
	s.byTitleUser[key] = id

	log.Printf("[prequeue] Created prequeue %s for title=%s user=%s scope=%s mediaType=%s", id, titleID, userID, settingsScopeKey, mediaType)

	return entry, true
}

// MakePersistent pins an existing entry until it is explicitly deleted. This
// lets a manual request adopt work already started by the details prequeue.
func (s *PrequeueStore) MakePersistent(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.entries[id]
	if !ok {
		return false
	}
	entry.Persistent = true
	entry.Reason = ManualPrequeueReason
	entry.ExpiresAt = manualPrequeueExpiry
	if entry.Status == PrequeueStatusReady && entry.StreamPath != "" {
		s.saveReadyEntry(entry)
	}
	return true
}

// Get retrieves a prequeue entry by ID
func (s *PrequeueStore) Get(id string) (*PrequeueEntry, bool) {
	return s.get(id, false)
}

// GetForPlayback rechecks local registrations before reusing prepared media.
// Status polling retains its cheap validation cache. External URLs are checked
// separately by the handler, so they do not acquire a second remote probe here.
func (s *PrequeueStore) GetForPlayback(id string) (*PrequeueEntry, bool) {
	return s.get(id, true)
}
