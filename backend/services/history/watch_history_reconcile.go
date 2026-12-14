package history

import (
	"sort"
	"strings"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

func (s *Service) ensureWatchHistoryUserLocked(userID string) map[string]models.WatchHistoryItem {
	perUser, ok := s.watchHistory[userID]
	if !ok {
		perUser = make(map[string]models.WatchHistoryItem)
		s.watchHistory[userID] = perUser
	}
	return perUser
}

func episodeScopedIndexKeys(externalIDs map[string]string) []string {
	if len(externalIDs) == 0 {
		return nil
	}
	keys := make([]string, 0, 4)
	for _, idType := range []string{"episodeTvdb", "episodeTmdb", "episodeImdb", "episodeTrakt"} {
		if idValue := strings.TrimSpace(externalIDs[idType]); idValue != "" {
			keys = append(keys, strings.ToLower(idType)+":"+strings.ToLower(idValue))
		}
	}
	return keys
}

type watchHistoryReconcileIndexKey struct {
	seriesToken string
	season      int
	number      int
}

type watchHistoryReconcileIndex struct {
	byEpisode  map[watchHistoryReconcileIndexKey]map[string]struct{}
	byAbsolute map[watchHistoryReconcileIndexKey]map[string]struct{}
}

func newWatchHistoryReconcileIndex(perUser map[string]models.WatchHistoryItem) *watchHistoryReconcileIndex {
	idx := &watchHistoryReconcileIndex{
		byEpisode:  make(map[watchHistoryReconcileIndexKey]map[string]struct{}),
		byAbsolute: make(map[watchHistoryReconcileIndexKey]map[string]struct{}),
	}
	for key, item := range perUser {
		idx.add(key, item)
	}
	return idx
}

func (idx *watchHistoryReconcileIndex) add(itemKey string, item models.WatchHistoryItem) {
	if idx == nil || item.MediaType != "episode" || item.SeasonNumber <= 0 || item.EpisodeNumber <= 0 || len(item.ExternalIDs) == 0 {
		return
	}
	seriesIDs := canonicalSeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs)
	absolute, hasAbsolute := positiveExternalIDInt(item.ExternalIDs, "absoluteEpisode")
	for provider, id := range seriesIDs {
		provider = strings.ToLower(strings.TrimSpace(provider))
		id = strings.ToLower(strings.TrimSpace(id))
		if provider == "" || id == "" {
			continue
		}
		seriesToken := provider + "\x00" + id
		idx.addKey(idx.byEpisode, watchHistoryReconcileIndexKey{seriesToken: seriesToken, season: item.SeasonNumber, number: item.EpisodeNumber}, itemKey)
		if hasAbsolute {
			idx.addKey(idx.byAbsolute, watchHistoryReconcileIndexKey{seriesToken: seriesToken, season: item.SeasonNumber, number: absolute}, itemKey)
		}
	}
}

func (idx *watchHistoryReconcileIndex) addKey(index map[watchHistoryReconcileIndexKey]map[string]struct{}, key watchHistoryReconcileIndexKey, itemKey string) {
	items := index[key]
	if items == nil {
		items = make(map[string]struct{})
		index[key] = items
	}
	items[itemKey] = struct{}{}
}

func (idx *watchHistoryReconcileIndex) candidates(item models.WatchHistoryItem) map[string]struct{} {
	result := make(map[string]struct{})
	if idx == nil {
		return result
	}
	seriesIDs := canonicalSeriesExternalIDs(item.SeriesID, item.ItemID, item.ExternalIDs)
	absolute, hasAbsolute := positiveExternalIDInt(item.ExternalIDs, "absoluteEpisode")
	for provider, id := range seriesIDs {
		provider = strings.ToLower(strings.TrimSpace(provider))
		id = strings.ToLower(strings.TrimSpace(id))
		if provider == "" || id == "" {
			continue
		}
		seriesToken := provider + "\x00" + id
		idx.addCandidates(result, idx.byEpisode[watchHistoryReconcileIndexKey{seriesToken: seriesToken, season: item.SeasonNumber, number: item.EpisodeNumber}])
		idx.addCandidates(result, idx.byAbsolute[watchHistoryReconcileIndexKey{seriesToken: seriesToken, season: item.SeasonNumber, number: item.EpisodeNumber}])
		if hasAbsolute {
			idx.addCandidates(result, idx.byEpisode[watchHistoryReconcileIndexKey{seriesToken: seriesToken, season: item.SeasonNumber, number: absolute}])
			idx.addCandidates(result, idx.byAbsolute[watchHistoryReconcileIndexKey{seriesToken: seriesToken, season: item.SeasonNumber, number: absolute}])
		}
	}
	return result
}

func (idx *watchHistoryReconcileIndex) addCandidates(dst, src map[string]struct{}) {
	for key := range src {
		dst[key] = struct{}{}
	}
}

func reconcileEquivalentEpisodeWatchHistoryLocked(perUser map[string]models.WatchHistoryItem) bool {
	if len(perUser) < 2 {
		return false
	}
	items := make([]models.WatchHistoryItem, 0, len(perUser))
	for _, item := range perUser {
		if item.MediaType == "episode" && item.SeasonNumber > 0 && item.EpisodeNumber > 0 && len(item.ExternalIDs) > 0 {
			items = append(items, item)
		}
	}
	if len(items) < 2 {
		return false
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ID < items[j].ID
		}
		return items[i].UpdatedAt.Before(items[j].UpdatedAt)
	})

	index := newWatchHistoryReconcileIndex(perUser)
	changed := false
	for _, item := range items {
		if previous, exists := perUser[item.ID]; !exists || watchHistoryItemsDiffer(previous, item) {
			changed = true
		}
		perUser[item.ID] = item
		index.add(item.ID, item)
		for key := range index.candidates(item) {
			if key == item.ID {
				continue
			}
			candidate, exists := perUser[key]
			if !exists || candidate.MediaType != "episode" || candidate.SeasonNumber != item.SeasonNumber ||
				!watchHistorySeriesIdentitiesCompatible(candidate, item) ||
				!watchHistoryEquivalentEpisodeIDsMatch(candidate, item) {
				continue
			}
			updated, updatedCandidate := mergeEquivalentEpisodeWatchHistoryItem(item, candidate)
			if !updatedCandidate {
				continue
			}
			perUser[key] = updated
			index.add(key, updated)
			changed = true
		}
	}
	return changed
}

func watchHistoryItemsDiffer(a, b models.WatchHistoryItem) bool {
	if a.Watched != b.Watched ||
		a.Source != b.Source ||
		a.WatchedSeconds != b.WatchedSeconds ||
		!a.WatchedAt.Equal(b.WatchedAt) ||
		!a.UpdatedAt.Equal(b.UpdatedAt) ||
		len(a.ExternalIDs) != len(b.ExternalIDs) {
		return true
	}
	for k, v := range a.ExternalIDs {
		if b.ExternalIDs[k] != v {
			return true
		}
	}
	return false
}

func syncEquivalentEpisodeWatchHistoryLocked(perUser map[string]models.WatchHistoryItem, canonicalKey string, item models.WatchHistoryItem) {
	if item.MediaType != "episode" || item.SeasonNumber <= 0 || item.EpisodeNumber <= 0 || len(item.ExternalIDs) == 0 {
		return
	}

	for key, candidate := range perUser {
		if key == canonicalKey ||
			candidate.MediaType != "episode" ||
			candidate.SeasonNumber != item.SeasonNumber ||
			!watchHistorySeriesIdentitiesCompatible(candidate, item) ||
			!watchHistoryEquivalentEpisodeIDsMatch(candidate, item) {
			continue
		}

		updated, changed := mergeEquivalentEpisodeWatchHistoryItem(item, candidate)
		if !changed {
			continue
		}
		perUser[key] = updated
	}
}

func mergeEquivalentEpisodeWatchHistoryItem(source, target models.WatchHistoryItem) (models.WatchHistoryItem, bool) {
	if !preferEquivalentEpisodeWatchHistoryState(source, target) {
		return target, false
	}
	updated := target
	updated.Watched = source.Watched
	if source.WatchedSeconds > updated.WatchedSeconds {
		updated.WatchedSeconds = source.WatchedSeconds
	}
	updated.UpdatedAt = source.UpdatedAt
	if source.Watched {
		updated.WatchedAt = source.WatchedAt
		updated.Source = source.Source
	}
	updated.ExternalIDs = make(map[string]string, len(target.ExternalIDs)+len(source.ExternalIDs))
	for k, v := range target.ExternalIDs {
		updated.ExternalIDs[k] = v
	}
	for k, v := range source.ExternalIDs {
		if v != "" {
			updated.ExternalIDs[k] = v
		}
	}
	return updated, watchHistoryItemsDiffer(target, updated)
}

func preferEquivalentEpisodeWatchHistoryState(source, target models.WatchHistoryItem) bool {
	sourceTime := watchHistoryImportStateTime(source)
	targetTime := watchHistoryImportStateTime(target)
	if !sourceTime.Equal(targetTime) {
		return sourceTime.After(targetTime)
	}
	if source.Watched != target.Watched {
		return !source.Watched
	}
	return false
}

func watchHistorySeriesIdentitiesCompatible(a, b models.WatchHistoryItem) bool {
	aIDs := canonicalSeriesExternalIDs(a.SeriesID, a.ItemID, a.ExternalIDs)
	bIDs := canonicalSeriesExternalIDs(b.SeriesID, b.ItemID, b.ExternalIDs)
	if len(aIDs) == 0 || len(bIDs) == 0 {
		return false
	}
	for provider, aID := range aIDs {
		if aID == "" {
			continue
		}
		if bID := bIDs[provider]; bID != "" && strings.EqualFold(aID, bID) {
			return true
		}
	}
	return false
}

func watchHistoryEquivalentEpisodeIDsMatch(candidate, item models.WatchHistoryItem) bool {
	if candidate.EpisodeNumber == item.EpisodeNumber {
		return hasMatchingExternalID(candidate.ExternalIDs, item.ExternalIDs)
	}
	if !watchHistoryAbsoluteEpisodeDuplicateMatch(candidate.EpisodeNumber, item.EpisodeNumber, candidate.ExternalIDs, item.ExternalIDs) {
		return false
	}
	// Different episode numbers are aliases when an episode-scoped provider ID
	// agrees. If both rows carry episode IDs and they disagree, show-level IDs
	// merely prove that the rows belong to the same series; they must not merge
	// adjacent episodes whose stale absolute numbers happen to collide.
	if hasMatchingEpisodeScopedExternalID(candidate.ExternalIDs, item.ExternalIDs) {
		return true
	}
	if hasEpisodeScopedExternalIDs(candidate.ExternalIDs) && hasEpisodeScopedExternalIDs(item.ExternalIDs) {
		return false
	}

	// Preserve compatibility with legacy absolute-number rows that predate
	// episode-scoped IDs (for example S23E1164 versus S23E09, abs 1164). This
	// requires one row's episode number to be the other's absolute number; equal
	// absolute metadata alone is not enough.
	candidateAbsolute, candidateHasAbsolute := positiveExternalIDInt(candidate.ExternalIDs, "absoluteEpisode")
	itemAbsolute, itemHasAbsolute := positiveExternalIDInt(item.ExternalIDs, "absoluteEpisode")
	return (itemHasAbsolute && !candidateHasAbsolute && candidate.EpisodeNumber == itemAbsolute) ||
		(candidateHasAbsolute && !itemHasAbsolute && item.EpisodeNumber == candidateAbsolute)
}

func hasMatchingEpisodeScopedExternalID(a, b map[string]string) bool {
	a = mediaidentity.NormalizeExternalIDs(a)
	b = mediaidentity.NormalizeExternalIDs(b)
	for _, key := range []string{"episodeTvdb", "episodeTmdb", "episodeImdb", "episodeTrakt"} {
		if a[key] != "" && strings.EqualFold(a[key], b[key]) {
			return true
		}
	}
	return false
}

func watchHistoryAbsoluteEpisodeDuplicateMatch(candidateEpisode, updateEpisode int, candidateExternalIDs, updateExternalIDs map[string]string) bool {
	candidateAbsolute, candidateHasAbsolute := positiveExternalIDInt(candidateExternalIDs, "absoluteEpisode")
	updateAbsolute, updateHasAbsolute := positiveExternalIDInt(updateExternalIDs, "absoluteEpisode")
	smallerEpisode := candidateEpisode
	if updateEpisode < smallerEpisode {
		smallerEpisode = updateEpisode
	}
	if updateHasAbsolute && candidateEpisode == updateAbsolute && updateAbsolute > smallerEpisode {
		return true
	}
	if candidateHasAbsolute && updateEpisode == candidateAbsolute && candidateAbsolute > smallerEpisode {
		return true
	}
	return candidateHasAbsolute && updateHasAbsolute && candidateAbsolute == updateAbsolute && candidateAbsolute > smallerEpisode
}
