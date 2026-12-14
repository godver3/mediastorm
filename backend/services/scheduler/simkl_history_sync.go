package scheduler

import (
	"errors"
	"fmt"
	"log"
	"novastream/config"
	"novastream/models"
	"novastream/services/simkl"
	"strings"
	"time"
)

// executeSimklHistorySync syncs watch history between Simkl and local.
// Live scrobble already uses POST /sync/history; scheduled export heals misses.
func (s *Service) executeSimklHistorySync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	historySvc := s.historyService
	simklClient := s.simklClient
	s.mu.RUnlock()

	if historySvc == nil {
		return SyncResult{}, errors.New("history service not configured")
	}
	if simklClient == nil {
		return SyncResult{}, errors.New("simkl client not configured")
	}

	simklAccountID := task.Config["simklAccountId"]
	profileID, err := s.resolveTaskProfileID(task)
	if simklAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing simklAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	syncDirection := task.Config["syncDirection"]
	if syncDirection == "" {
		syncDirection = "simkl_to_local"
	}
	dryRun := task.Config["dryRun"] == "true"

	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}
	simklAccount := settings.Simkl.GetAccountByID(simklAccountID)
	if simklAccount == nil {
		return SyncResult{}, errors.New("simkl account not found")
	}
	if simklAccount.ClientID == "" || simklAccount.AccessToken == "" {
		return SyncResult{}, errors.New("simkl account not authenticated")
	}
	if _, err := simklClient.EnsureValidToken(simklAccount, s.configManager); err != nil {
		return SyncResult{}, err
	}

	switch syncDirection {
	case "simkl_to_local":
		return s.syncSimklHistoryToLocal(task, simklAccount, profileID, dryRun)
	case "local_to_simkl":
		return s.syncLocalHistoryToSimkl(task, simklAccount, profileID, dryRun)
	case "bidirectional":
		importResult, err := s.syncSimklHistoryToLocal(task, simklAccount, profileID, dryRun)
		if err != nil {
			return importResult, err
		}
		exportResult, err := s.syncLocalHistoryToSimkl(task, simklAccount, profileID, dryRun)
		if err != nil {
			return combineHistorySyncResults(importResult, exportResult), err
		}
		return combineHistorySyncResults(importResult, exportResult), nil
	default:
		return SyncResult{}, fmt.Errorf("unknown sync direction: %s", syncDirection)
	}
}

// syncSimklHistoryToLocal imports watch history from Simkl into local history.
func (s *Service) syncSimklHistoryToLocal(task config.ScheduledTask, simklAccount *config.SimklAccount, profileID string, dryRun bool) (SyncResult, error) {
	s.mu.RLock()
	historySvc := s.historyService
	simklClient := s.simklClient
	s.mu.RUnlock()

	result := SyncResult{DryRun: dryRun}

	activities, err := simklClient.GetActivities(simklAccount.ClientID, simklAccount.AccessToken)
	if err != nil {
		return result, fmt.Errorf("fetch simkl activities: %w", err)
	}
	latestActivity := latestTimeInSimklActivity(activities)
	savedActivity := strings.TrimSpace(task.Config["lastSimklActivityAt"])
	if task.Config["fullSync"] == "true" || task.Config["simklHistoryImportVersion"] != "2" {
		savedActivity = ""
	}
	if savedActivity != "" && !latestActivity.IsZero() {
		savedAt, parseErr := time.Parse(time.RFC3339, savedActivity)
		if parseErr == nil && !latestActivity.After(savedAt) {
			log.Printf("[scheduler] Simkl history unchanged since %s; skipping listing calls", savedActivity)
			return result, nil
		}
	}

	var responses []*simkl.AllItemsResponse
	if savedActivity == "" {
		log.Printf("[scheduler] Performing initial Simkl history sync using sequential bucket fetches")
		for _, bucket := range []string{"movies", "shows", "anime"} {
			resp, err := simklClient.GetInitialSyncItems(simklAccount.ClientID, simklAccount.AccessToken, bucket)
			if err != nil {
				return result, fmt.Errorf("fetch simkl %s history: %w", bucket, err)
			}
			responses = append(responses, resp)
		}
	} else {
		log.Printf("[scheduler] Fetching Simkl history delta since %s", savedActivity)
		resp, err := simklClient.GetAllItemsSince(simklAccount.ClientID, simklAccount.AccessToken, savedActivity)
		if err != nil {
			return result, fmt.Errorf("fetch simkl history delta: %w", err)
		}
		responses = append(responses, resp)
	}

	watched := true
	seen := make(map[string]bool)
	var updates []models.WatchHistoryUpdate
	for _, resp := range responses {
		for _, update := range s.simklAllItemsToWatchHistory(resp, &watched) {
			key := strings.ToLower(update.MediaType) + ":" + strings.ToLower(update.ItemID)
			if seen[key] {
				continue
			}
			seen[key] = true
			if dryRun {
				result.ToAdd = append(result.ToAdd, config.DryRunItem{Name: update.Name, MediaType: update.MediaType, ID: update.ItemID})
				continue
			}
			updates = append(updates, update)
		}
	}

	if dryRun {
		result.Count = len(result.ToAdd)
		return result, nil
	}
	if len(updates) > 0 {
		imported, err := historySvc.ImportWatchHistory(profileID, updates)
		if err != nil {
			return result, fmt.Errorf("import simkl watch history: %w", err)
		}
		result.Count = imported
	}
	if !latestActivity.IsZero() {
		result.Config = map[string]string{"lastSimklActivityAt": latestActivity.UTC().Format(time.RFC3339), "simklHistoryImportVersion": "2"}
	}
	log.Printf("[scheduler] Imported %d/%d items from Simkl history", result.Count, len(updates))
	return result, nil
}
