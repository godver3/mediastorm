package hiddenitems

import (
	"errors"
	"maps"
	"strings"

	"novastream/models"
)

// ErrCopyTargetNotEmpty means the person receiving copied hidden titles
// already hides some.
var ErrCopyTargetNotEmpty = errors.New("this person already has hidden titles")

// CopyUser gives targetID, who must hide nothing yet, sourceID's hidden titles.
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
	copied := make(map[string]models.HiddenItem, len(s.items[sourceID]))
	for key, item := range s.items[sourceID] {
		item.ExternalIDs = maps.Clone(item.ExternalIDs)
		copied[key] = item
	}
	s.items[targetID] = copied
	s.rebuildUserIndexLocked(targetID)
	if err := s.saveLocked(); err != nil {
		delete(s.items, targetID)
		s.rebuildUserIndexLocked(targetID)
		return err
	}
	return nil
}
