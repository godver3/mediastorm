package customlists

import (
	"errors"
	"maps"
	"strings"

	"novastream/models"
)

// ErrCopyTargetNotEmpty means the person receiving copied lists already has
// some.
var ErrCopyTargetNotEmpty = errors.New("this person already has custom lists")

// CopyUser gives targetID, who must have no lists, copies of sourceID's lists
// and returns the new list ID for each source list ID.
func (s *Service) CopyUser(sourceID, targetID string) (map[string]string, error) {
	sourceID, targetID = strings.TrimSpace(sourceID), strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return nil, ErrUserIDRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if target := s.data[targetID]; target != nil && len(target.lists) > 0 {
		return nil, ErrCopyTargetNotEmpty
	}
	source := s.data[sourceID]
	if source == nil || len(source.lists) == 0 {
		return map[string]string{}, nil
	}

	newIDs := make(map[string]string, len(source.lists))
	copied := &userCollection{
		lists: make(map[string]models.CustomList, len(source.lists)),
		items: make(map[string]map[string]models.WatchlistItem, len(source.lists)),
	}
	for sourceListID, list := range source.lists {
		list.ID = generateListID()
		newIDs[sourceListID] = list.ID
		copied.lists[list.ID] = list
		items := make(map[string]models.WatchlistItem, len(source.items[sourceListID]))
		for key, item := range source.items[sourceListID] {
			item.ExternalIDs = maps.Clone(item.ExternalIDs)
			item.Genres = append([]string(nil), item.Genres...)
			items[key] = item
		}
		copied.items[list.ID] = items
	}
	s.data[targetID] = copied
	if err := s.saveLocked(); err != nil {
		delete(s.data, targetID)
		return nil, err
	}
	return newIDs, nil
}
