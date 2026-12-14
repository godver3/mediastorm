package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/models"
	"novastream/services/plex"
	"novastream/services/qualityprofiles"
	"novastream/services/trakt"
)

func (s *Service) applyCanonicalEpisode(provider, titleID string, originalSeason, originalEpisode int, episodeIDs map[string]string, localEpisode models.SeriesEpisode, absoluteEpisode int, episodeTitle string) (int, int, int, string) {
	addResolvedEpisodeExternalIDs(episodeIDs, localEpisode)
	if localEpisode.AbsoluteEpisodeNumber > 0 {
		absoluteEpisode = localEpisode.AbsoluteEpisodeNumber
	}
	if strings.TrimSpace(localEpisode.Name) != "" {
		episodeTitle = localEpisode.Name
	}
	if localEpisode.SeasonNumber != originalSeason || localEpisode.EpisodeNumber != originalEpisode {
		log.Printf("[scheduler] %s import: canonicalized episode %s S%02dE%02d abs=%d -> S%02dE%02d",
			provider, titleID, originalSeason, originalEpisode, absoluteEpisode, localEpisode.SeasonNumber, localEpisode.EpisodeNumber)
	}
	return localEpisode.SeasonNumber, localEpisode.EpisodeNumber, absoluteEpisode, episodeTitle
}

func addResolvedEpisodeExternalIDs(episodeIDs map[string]string, episode models.SeriesEpisode) {
	if episodeIDs == nil {
		return
	}
	if episode.TMDBID > 0 && strings.TrimSpace(episodeIDs["tmdb"]) == "" {
		episodeIDs["tmdb"] = strconv.FormatInt(episode.TMDBID, 10)
	}
	if episode.TVDBID > 0 && strings.TrimSpace(episodeIDs["tvdb"]) == "" {
		episodeIDs["tvdb"] = strconv.FormatInt(episode.TVDBID, 10)
	}
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	clone := make(map[string]string, len(values))
	for key, value := range values {
		clone[key] = value
	}
	return clone
}

func traktAbsoluteEpisodeNumber(episodeNumber int, extIDs map[string]string) int {
	if absolute, ok := positiveIntFromMap(extIDs, "absoluteEpisode"); ok {
		return absolute
	}
	return episodeNumber
}

func positiveIntFromMap(values map[string]string, key string) (int, bool) {
	if values == nil {
		return 0, false
	}
	value, err := strconv.Atoi(values[key])
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

// seriesIDToSyncIDs extracts show IDs from seriesID and external IDs for Trakt.
func seriesIDToSyncIDs(seriesID string, extIDs map[string]string) trakt.SyncIDs {
	ids := trakt.SyncIDs{}
	if v, ok := extIDs["tvdb"]; ok {
		ids.TVDB, _ = strconv.Atoi(v)
	}
	if v, ok := extIDs["tmdb"]; ok {
		ids.TMDB, _ = strconv.Atoi(v)
	}
	if v, ok := extIDs["imdb"]; ok {
		ids.IMDB = v
	}

	if ids.TVDB == 0 && ids.TMDB == 0 && ids.IMDB == "" && seriesID != "" {
		parts := strings.Split(seriesID, ":")
		if len(parts) >= 3 {
			provider := strings.ToLower(parts[0])
			numericID := parts[len(parts)-1]
			switch provider {
			case "tvdb":
				ids.TVDB, _ = strconv.Atoi(numericID)
			case "tmdb":
				ids.TMDB, _ = strconv.Atoi(numericID)
			case "imdb":
				ids.IMDB = fmt.Sprintf("tt%s", numericID)
			}
		}
	}

	return ids
}

// traktHistoryItemToUpdate converts a Trakt HistoryItem to a WatchHistoryUpdate.
// Returns nil if the item can't be mapped (missing IDs).
// showKey groups episodes by show for batched Trakt sync calls. It carries
// every show identifier we know so shows without a TVDB ID (tmdb-only player
// metadata) can still be exported/removed instead of being silently skipped.
type showKey struct {
	tvdbID int
	tmdbID int
	imdbID string
}

// traktShowKeyForItem derives the show grouping key and Trakt sync IDs for a
// local episode history item. ok is false when no show identifier is known.
func traktShowKeyForItem(item models.WatchHistoryItem) (showKey, trakt.SyncIDs, bool) {
	var sk showKey
	if item.ExternalIDs != nil {
		if id, ok := item.ExternalIDs["tvdb"]; ok {
			sk.tvdbID, _ = strconv.Atoi(id)
		}
		if id, ok := item.ExternalIDs["tmdb"]; ok {
			sk.tmdbID, _ = strconv.Atoi(id)
		}
		sk.imdbID = strings.ToLower(strings.TrimSpace(item.ExternalIDs["imdb"]))
	}
	if sk.tvdbID == 0 && sk.tmdbID == 0 && sk.imdbID == "" {
		return sk, trakt.SyncIDs{}, false
	}
	// Collapse aliases: a show keyed once with {tvdb} and once with {tvdb,tmdb}
	// must group together, so prefer the single strongest identifier.
	syncIDs := trakt.SyncIDs{TVDB: sk.tvdbID, TMDB: sk.tmdbID, IMDB: sk.imdbID}
	switch {
	case sk.tvdbID != 0:
		sk = showKey{tvdbID: sk.tvdbID}
	case sk.tmdbID != 0:
		sk = showKey{tmdbID: sk.tmdbID}
	default:
		sk = showKey{imdbID: sk.imdbID}
	}
	return sk, syncIDs, true
}

func traktShowKeyFromSyncIDs(ids trakt.SyncIDs) showKey {
	switch {
	case ids.TVDB > 0:
		return showKey{tvdbID: ids.TVDB}
	case ids.TMDB > 0:
		return showKey{tmdbID: ids.TMDB}
	default:
		return showKey{imdbID: strings.ToLower(strings.TrimSpace(ids.IMDB))}
	}
}

func (s *Service) traktHistoryItemToUpdate(item trakt.HistoryItem, watched *bool) *models.WatchHistoryUpdate {
	update := &models.WatchHistoryUpdate{
		Watched:   watched,
		WatchedAt: item.WatchedAt,
	}

	if item.Type == "movie" && item.Movie != nil {
		ids := trakt.IDsToMap(item.Movie.IDs)

		// Use prefixed IDs to match the player's format (e.g. "tvdb:movie:603")
		// Prefer TVDB > TMDB > IMDB to match the player's primary ID source.
		var itemID string
		if tvdbID, ok := ids["tvdb"]; ok && tvdbID != "" {
			itemID = fmt.Sprintf("tvdb:movie:%s", tvdbID)
		} else if tmdbID, ok := ids["tmdb"]; ok && tmdbID != "" {
			itemID = fmt.Sprintf("tmdb:movie:%s", tmdbID)
		} else if imdbID, ok := ids["imdb"]; ok && imdbID != "" {
			itemID = imdbID
		}
		if itemID == "" {
			return nil
		}

		update.MediaType = "movie"
		update.ItemID = itemID
		update.Name = item.Movie.Title
		update.Year = item.Movie.Year
		update.ExternalIDs = ids
	} else if item.Type == "episode" && item.Episode != nil && item.Show != nil {
		showIDs := trakt.IDsToMap(item.Show.IDs)
		episodeIDs := trakt.IDsToMap(item.Episode.IDs)
		seasonNumber, episodeNumber, absoluteEpisode, episodeTitle := s.canonicalizeTraktEpisode(showIDs, episodeIDs, *item.Episode)
		addEpisodeExternalIDs(showIDs, episodeIDs, absoluteEpisode)

		// Build episode-specific composite ID: tvdb:series:SHOWID:s01e02
		// Prefer TVDB to match the player/details page ID format
		var seriesID, itemID string
		if tvdbID, ok := showIDs["tvdb"]; ok && tvdbID != "" {
			seriesID = fmt.Sprintf("tvdb:series:%s", tvdbID)
			itemID = fmt.Sprintf("tvdb:series:%s:s%02de%02d", tvdbID, seasonNumber, episodeNumber)
		} else if tmdbID, ok := showIDs["tmdb"]; ok && tmdbID != "" {
			seriesID = fmt.Sprintf("tmdb:tv:%s", tmdbID)
			itemID = fmt.Sprintf("tmdb:tv:%s:s%02de%02d", tmdbID, seasonNumber, episodeNumber)
		} else if imdbID, ok := showIDs["imdb"]; ok && imdbID != "" {
			seriesID = fmt.Sprintf("imdb:%s", imdbID)
			itemID = fmt.Sprintf("imdb:%s:s%02de%02d", imdbID, seasonNumber, episodeNumber)
		}
		if itemID == "" {
			return nil
		}

		update.MediaType = "episode"
		update.ItemID = itemID
		update.Name = episodeTitle
		update.Year = item.Show.Year
		update.ExternalIDs = showIDs
		update.SeriesID = seriesID
		update.SeriesName = item.Show.Title
		update.SeasonNumber = seasonNumber
		update.EpisodeNumber = episodeNumber
	} else {
		return nil
	}

	return update
}

// QualityPresetSyncer checks quality presets for upstream updates.
type QualityPresetSyncer interface {
	SyncDue(ctx context.Context, force bool) (*qualityprofiles.SyncDueResult, error)
}

// SetQualityPresetSyncer sets the quality preset service for sync tasks.
func (s *Service) SetQualityPresetSyncer(syncer QualityPresetSyncer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.qualityPresets = syncer
}

// executeQualityPresetSync checks every preset whose schedule is due; each
// preset's sync mode decides whether updates are applied or staged.
func (s *Service) executeQualityPresetSync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	syncer := s.qualityPresets
	s.mu.RUnlock()
	ctx := s.taskContext()
	if syncer == nil {
		return SyncResult{}, errors.New("quality preset service not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.configManager != nil {
		if settings, err := s.configManager.Load(); err == nil && settings.QualityPresets.Disabled {
			return SyncResult{Message: "Quality presets are switched off; nothing checked"}, nil
		}
	}
	res, err := syncer.SyncDue(ctx, task.Config["force"] == "true")
	if err != nil {
		return SyncResult{}, fmt.Errorf("quality preset sync failed: %w", err)
	}
	msg := fmt.Sprintf("Checked %d preset(s): %d updated, %d waiting for approval", res.Checked, res.Applied, res.Staged)
	if len(res.Errors) > 0 {
		return SyncResult{Count: res.Applied, Message: msg}, fmt.Errorf("%s; %d failed: %s", msg, len(res.Errors), strings.Join(res.Errors, "; "))
	}
	return SyncResult{Count: res.Applied, Message: msg}, nil
}

// executePrewarm runs the prewarm task to pre-resolve configured home-shelf items.
func (s *Service) executePrewarm(task config.ScheduledTask) (SyncResult, error) {
	if s.prewarmService == nil {
		return SyncResult{}, errors.New("prewarm service not configured")
	}

	prewarmResult, err := s.prewarmService.RunOnceWithConfig(s.taskContext(), task.Config)
	if err != nil {
		return SyncResult{}, fmt.Errorf("prewarm failed: %w", err)
	}

	return SyncResult{
		Count:   prewarmResult.Warmed,
		Message: fmt.Sprintf("Warmed %d, skipped %d, failed %d, removed %d", prewarmResult.Warmed, prewarmResult.Skipped, prewarmResult.Failed, prewarmResult.Removed),
	}, nil
}

// executePlexHistorySync imports watch history from Plex into a local profile.
func (s *Service) executePlexHistorySync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	historySvc := s.historyService
	s.mu.RUnlock()

	if historySvc == nil {
		return SyncResult{}, errors.New("history service not configured")
	}

	plexAccountID := task.Config["plexAccountId"]
	profileID, err := s.resolveTaskProfileID(task)

	if plexAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing plexAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	dryRun := task.Config["dryRun"] == "true"
	if dryRun {
		log.Printf("[scheduler] DRY RUN mode enabled for Plex history sync")
	}

	// Parse optional plexUserId for filtering to a specific Plex Home user
	plexUserID := 0
	if uid := task.Config["plexUserId"]; uid != "" {
		if parsed, parseErr := strconv.Atoi(uid); parseErr == nil {
			plexUserID = parsed
		}
	}

	// Load settings to get Plex account
	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}

	plexAccount := settings.Plex.GetAccountByID(plexAccountID)
	if plexAccount == nil {
		return SyncResult{}, errors.New("plex account not found")
	}
	if plexAccount.AuthToken == "" {
		return SyncResult{}, errors.New("plex account not authenticated")
	}

	// New tasks pin history sync to one server connection. Keep the all-server
	// behavior for existing tasks that predate these config fields.
	serverID := strings.TrimSpace(task.Config["plexServerId"])
	serverURL := strings.TrimSpace(task.Config["plexServerUrl"])
	log.Printf("[scheduler] Plex history configuration task=%q account=%q accountName=%q profile=%q server=%q plexUser=%d dryRun=%v fullSync=%v",
		task.ID, plexAccount.ID, plexAccount.Name, profileID, serverID, plexUserID, dryRun, task.Config["fullSync"] == "true")
	var historyItems []plex.WatchHistoryItem
	if serverID != "" && serverURL != "" {
		historyItems, err = s.plexClient.GetWatchHistoryForServer(plexAccount.AuthToken, serverID, serverURL, 5000, plexUserID)
	} else {
		historyItems, err = s.plexClient.GetAllWatchHistory(plexAccount.AuthToken, 5000, plexUserID)
	}
	if err != nil {
		return SyncResult{}, fmt.Errorf("fetch plex history: %w", err)
	}

	log.Printf("[scheduler] Fetched %d Plex history items", len(historyItems))

	result := SyncResult{DryRun: dryRun}
	var updates []models.WatchHistoryUpdate

	skippedIdentity := 0
	for _, item := range historyItems {
		update, ok := plexHistoryUpdate(item)
		if !ok {
			skippedIdentity++
			log.Printf("[scheduler] Plex history: skipping %q (%s): no usable catalog identity or episode coordinates", item.Title, item.Type)
			continue
		}
		if dryRun {
			name := update.Name
			if update.MediaType == "episode" && update.SeriesName != "" {
				name = fmt.Sprintf("%s S%02dE%02d", update.SeriesName, update.SeasonNumber, update.EpisodeNumber)
			}
			result.ToAdd = append(result.ToAdd, config.DryRunItem{
				Name: name, MediaType: update.MediaType, ID: update.ItemID,
			})
			continue
		}
		updates = append(updates, update)
	}
	if skippedIdentity > 0 {
		result.Message = fmt.Sprintf("Skipped %d Plex history items without a usable catalog identity", skippedIdentity)
	}

	if dryRun {
		result.Count = len(result.ToAdd)
		return result, nil
	}

	if len(updates) > 0 {
		imported, err := historySvc.ImportWatchHistory(profileID, updates)
		if err != nil {
			return result, fmt.Errorf("import watch history: %w", err)
		}
		result.Count = imported
		log.Printf("[scheduler] Imported %d/%d Plex history items", imported, len(updates))
	}

	return result, nil
}
