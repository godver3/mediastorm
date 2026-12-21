package history

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"novastream/models"
)

// ErrCopyTargetNotEmpty means the person receiving a copied history already
// has one; copying never merges two people's histories.
var ErrCopyTargetNotEmpty = errors.New("this person already has watch history")

// CopyUser gives targetID, who must have no watch state yet, sourceID's watch
// history, resume positions and chosen episode orders. Nothing is scrobbled:
// the plays were reported when they happened. Resume positions in Live TV
// recordings are left out because recordings belong to one person.
func (s *Service) CopyUser(sourceID, targetID string) error {
	sourceID, targetID = strings.TrimSpace(sourceID), strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return ErrUserIDRequired
	}

	if s.useDB() {
		ctx := context.Background()
		orderings, err := s.store.SeriesOrdering().ListAll(ctx)
		if err != nil {
			return err
		}
		for _, pref := range orderings[sourceID] {
			if err := s.store.SeriesOrdering().Upsert(ctx, targetID, &pref); err != nil {
				return fmt.Errorf("copy episode order: %w", err)
			}
		}
	}

	recordingTitles := s.recordingTitleSetForUser(sourceID)

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.watchHistory[targetID]) > 0 || len(s.playbackProgress[targetID]) > 0 {
		return ErrCopyTargetNotEmpty
	}
	s.bumpWatchStateRevisionLocked(targetID)

	watched := make(map[string]models.WatchHistoryItem, len(s.watchHistory[sourceID]))
	for key, item := range s.watchHistory[sourceID] {
		item.ExternalIDs = maps.Clone(item.ExternalIDs)
		watched[key] = item
	}
	progress := make(map[string]models.PlaybackProgress, len(s.playbackProgress[sourceID]))
	for key, item := range s.playbackProgress[sourceID] {
		if isLiveTVRecordingProgress(item) || isLegacyRecordingTitleProgress(item, recordingTitles) {
			continue
		}
		item.ExternalIDs = maps.Clone(item.ExternalIDs)
		progress[key] = item
	}

	s.watchHistory[targetID] = watched
	if err := s.saveWatchHistoryLocked(); err != nil {
		delete(s.watchHistory, targetID)
		return fmt.Errorf("copy watch history: %w", err)
	}
	s.playbackProgress[targetID] = progress
	if err := s.savePlaybackProgressLocked(); err != nil {
		delete(s.playbackProgress, targetID)
		return fmt.Errorf("copy resume positions: %w", err)
	}
	s.invalidateContinueWatchingLocked(targetID)
	return nil
}
