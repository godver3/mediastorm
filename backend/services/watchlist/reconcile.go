package watchlist

import (
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// Reconcile normalizes watchlist identities, merges equivalent variants, and
// persists the canonicalized state. It is intended for one-off cleanup and safe
// to call repeatedly.
func (s *Service) Reconcile() error {
	if err := s.load(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	reconciled := make(map[string]map[string]models.WatchlistItem, len(s.items))
	for userID, items := range s.items {
		perUser := make(map[string]models.WatchlistItem, len(items))
		for _, item := range items {
			normalised := normaliseItem(item)
			merged, found := s.takeMergedItemLocked(perUser, normalised.MediaType, normalised.ID, normalised.ExternalIDs)
			if found {
				normalised = mergeWatchlistItems(merged, normalised)
			}
			perUser[normalised.Key()] = normalised
		}
		reconciled[userID] = perUser
	}
	s.items = reconciled
	reconciledTombstones := make(map[string]map[string]models.WatchlistTombstone, len(s.tombstones))
	for userID, tombstones := range s.tombstones {
		perUser := make(map[string]models.WatchlistTombstone, len(tombstones))
		for _, tombstone := range tombstones {
			normalised := normaliseTombstone(tombstone)
			merged, found := takeMergedTombstone(perUser, normalised.MediaType, normalised.ID, normalised.ExternalIDs)
			if found {
				normalised = mergeTombstones(merged, normalised)
			}
			perUser[normalised.Key()] = normalised
		}
		reconciledTombstones[userID] = perUser
	}
	s.tombstones = reconciledTombstones
	return s.saveLocked()
}

func (s *Service) takeMergedItemLocked(perUser map[string]models.WatchlistItem, mediaType, canonicalID string, externalIDs map[string]string) (models.WatchlistItem, bool) {
	var merged models.WatchlistItem
	found := false
	for _, key := range watchlistCandidateKeys(mediaType, canonicalID, externalIDs) {
		existing, ok := perUser[key]
		if !ok {
			continue
		}
		if !found {
			merged = existing
			found = true
		} else {
			merged = mergeWatchlistItems(merged, existing)
		}
		delete(perUser, key)
	}
	for key, existing := range perUser {
		if !watchlistItemsEquivalent(mediaType, canonicalID, externalIDs, existing) {
			continue
		}
		if !found {
			merged = existing
			found = true
		} else {
			merged = mergeWatchlistItems(merged, existing)
		}
		delete(perUser, key)
	}
	return merged, found
}

func mergeWatchlistItems(base, incoming models.WatchlistItem) models.WatchlistItem {
	base.ExternalIDs = normaliseExternalIDs(base.ExternalIDs)
	incoming.ExternalIDs = normaliseExternalIDs(incoming.ExternalIDs)
	if base.ID == "" {
		base.ID = incoming.ID
	}
	if base.MediaType == "" {
		base.MediaType = incoming.MediaType
	}
	if base.Name == "" {
		base.Name = incoming.Name
	}
	if base.Overview == "" {
		base.Overview = incoming.Overview
	}
	if base.Year == 0 {
		base.Year = incoming.Year
	}
	if base.PosterURL == "" {
		base.PosterURL = incoming.PosterURL
	}
	if base.TextPosterURL == "" {
		base.TextPosterURL = incoming.TextPosterURL
	}
	if base.BackdropURL == "" {
		base.BackdropURL = incoming.BackdropURL
	}
	if base.RuntimeMinutes == 0 {
		base.RuntimeMinutes = incoming.RuntimeMinutes
	}
	if strings.TrimSpace(base.Status) == "" {
		base.Status = incoming.Status
	}
	if strings.TrimSpace(base.LifecycleStatus) == "" {
		base.LifecycleStatus = incoming.LifecycleStatus
	}
	if base.AddedAt.IsZero() || (!incoming.AddedAt.IsZero() && incoming.AddedAt.Before(base.AddedAt)) {
		base.AddedAt = incoming.AddedAt
	}
	if strings.TrimSpace(base.SyncSource) == "" {
		base.SyncSource = incoming.SyncSource
	}
	if base.SyncedAt == nil || (incoming.SyncedAt != nil && incoming.SyncedAt.After(*base.SyncedAt)) {
		base.SyncedAt = incoming.SyncedAt
	}
	base.ExternalIDs = mergeStringMaps(base.ExternalIDs, incoming.ExternalIDs)
	if len(base.Genres) == 0 && len(incoming.Genres) > 0 {
		base.Genres = append([]string{}, incoming.Genres...)
	}
	base.ID = canonicalWatchlistID(base.MediaType, base.ID, base.ExternalIDs)
	return base
}

func takeMergedTombstone(perUser map[string]models.WatchlistTombstone, mediaType, canonicalID string, externalIDs map[string]string) (models.WatchlistTombstone, bool) {
	var merged models.WatchlistTombstone
	found := false
	for _, key := range watchlistCandidateKeys(mediaType, canonicalID, externalIDs) {
		existing, ok := perUser[key]
		if !ok {
			continue
		}
		if !found {
			merged = existing
			found = true
		} else {
			merged = mergeTombstones(merged, existing)
		}
		delete(perUser, key)
	}
	for key, existing := range perUser {
		if !tombstoneMatchesIdentifier(existing, mediaType, canonicalID, externalIDs) {
			continue
		}
		if !found {
			merged = existing
			found = true
		} else {
			merged = mergeTombstones(merged, existing)
		}
		delete(perUser, key)
	}
	return merged, found
}

func mergeTombstones(base, incoming models.WatchlistTombstone) models.WatchlistTombstone {
	base.ExternalIDs = normaliseExternalIDs(base.ExternalIDs)
	incoming.ExternalIDs = normaliseExternalIDs(incoming.ExternalIDs)
	if base.ID == "" {
		base.ID = incoming.ID
	}
	if base.MediaType == "" {
		base.MediaType = incoming.MediaType
	}
	if base.Name == "" {
		base.Name = incoming.Name
	}
	if base.Year == 0 {
		base.Year = incoming.Year
	}
	if base.RemovedAt.IsZero() || (!incoming.RemovedAt.IsZero() && incoming.RemovedAt.After(base.RemovedAt)) {
		base.RemovedAt = incoming.RemovedAt
	}
	base.ExternalIDs = mergeStringMaps(base.ExternalIDs, incoming.ExternalIDs)
	base.ID = canonicalWatchlistID(base.MediaType, base.ID, base.ExternalIDs)
	return base
}

func mergeStringMaps(base, incoming map[string]string) map[string]string {
	return mediaidentity.MergeExternalIDs(base, incoming)
}

func normaliseExternalIDs(ids map[string]string) map[string]string {
	return mediaidentity.NormalizeExternalIDs(ids)
}

func canonicalWatchlistID(mediaType, id string, externalIDs map[string]string) string {
	return mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   mediaType,
		ID:          id,
		ExternalIDs: externalIDs,
	}).ID
}

func watchlistCandidateKeys(mediaType, canonicalID string, externalIDs map[string]string) []string {
	return mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   mediaType,
		ID:          canonicalID,
		ExternalIDs: externalIDs,
	}).CandidateKeys
}

func watchlistItemsEquivalent(mediaType, canonicalID string, externalIDs map[string]string, existing models.WatchlistItem) bool {
	incoming := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   mediaType,
		ID:          canonicalID,
		ExternalIDs: externalIDs,
	})
	current := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   existing.MediaType,
		ID:          existing.ID,
		ExternalIDs: existing.ExternalIDs,
	})
	return mediaidentity.Equivalent(incoming, current)
}

func tombstoneMatchesIdentifier(existing models.WatchlistTombstone, mediaType, canonicalID string, externalIDs map[string]string) bool {
	incoming := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   mediaType,
		ID:          canonicalID,
		ExternalIDs: externalIDs,
	})
	current := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   existing.MediaType,
		ID:          existing.ID,
		ExternalIDs: existing.ExternalIDs,
	})
	return mediaidentity.Equivalent(incoming, current)
}

func watchlistItemMatchesIdentifier(existing models.WatchlistItem, mediaType, id string) bool {
	targetKey := mediaidentity.Key(mediaType, id)
	if targetKey == "" {
		return false
	}
	current := mediaidentity.Resolve(mediaidentity.Input{
		MediaType:   existing.MediaType,
		ID:          existing.ID,
		ExternalIDs: existing.ExternalIDs,
	})
	for _, key := range current.CandidateKeys {
		if key == targetKey {
			return true
		}
	}
	return false
}

// RemoveMatching removes every stored item equivalent to the title (same
// identity rules as Contains) and records user-removal tombstones. It returns
// whether anything was removed.
func (s *Service) RemoveMatching(userID, mediaType, id string, externalIDs map[string]string) (bool, error) {
	userID = strings.TrimSpace(userID)
	mediaType = mediaidentity.NormalizeMediaType(mediaType)
	externalIDs = normaliseExternalIDs(externalIDs)
	if userID == "" || mediaType == "" || (strings.TrimSpace(id) == "" && len(externalIDs) == 0) {
		return false, nil
	}
	canonicalID := canonicalWatchlistID(mediaType, id, externalIDs)

	s.mu.RLock()
	var matches []models.WatchlistItem
	for _, existing := range s.items[userID] {
		if watchlistItemsEquivalent(mediaType, canonicalID, externalIDs, existing) ||
			(strings.TrimSpace(id) != "" && watchlistItemMatchesIdentifier(existing, mediaType, id)) {
			matches = append(matches, existing)
		}
	}
	s.mu.RUnlock()

	removed := false
	for _, item := range matches {
		ok, err := s.Remove(userID, item.MediaType, item.ID)
		if err != nil {
			return removed, err
		}
		removed = removed || ok
	}
	return removed, nil
}
