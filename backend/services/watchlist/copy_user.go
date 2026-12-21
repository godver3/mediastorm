package watchlist

import (
	"errors"
	"maps"
	"strings"

	"novastream/models"
)

// ErrCopyTargetNotEmpty means the person receiving a copied watchlist already
// has one.
var ErrCopyTargetNotEmpty = errors.New("this person already has a watchlist")

// CopyUser gives targetID, whose watchlist must be empty, sourceID's items
// with their original dates. The marks left by watchlist syncs are dropped:
// the source's syncs don't run for the copy.
func (s *Service) CopyUser(sourceID, targetID string) error {
	sourceID, targetID = strings.TrimSpace(sourceID), strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.items[targetID]) > 0 {
		return ErrCopyTargetNotEmpty
	}
	if len(s.items[sourceID]) == 0 {
		return nil
	}
	copied := make(map[string]models.WatchlistItem, len(s.items[sourceID]))
	for key, item := range s.items[sourceID] {
		item.ExternalIDs = maps.Clone(item.ExternalIDs)
		item.Genres = append([]string(nil), item.Genres...)
		item.SyncSource, item.SyncedAt = "", nil
		copied[key] = item
	}
	s.items[targetID] = copied
	if err := s.saveLocked(); err != nil {
		delete(s.items, targetID)
		return err
	}
	return nil
}
