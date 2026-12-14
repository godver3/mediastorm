package scheduler

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/backup"
	"novastream/services/epg"
	"novastream/services/history"
	"novastream/services/jellyfin"
	"novastream/services/prewarm"
	"novastream/services/scrob"
	"novastream/services/simkl"
	"novastream/services/watchlist"
)

// updateTaskStatus updates a task's status in the settings file
func (s *Service) updateTaskStatus(taskID string, err error, result SyncResult) {
	// Dry-run details live in their own file; write them outside the settings
	// lock held by Update below.
	if result.DryRun {
		details := &config.DryRunDetails{ToAdd: result.ToAdd, ToRemove: result.ToRemove}
		if saveErr := s.configManager.SaveDryRunDetails(taskID, details); saveErr != nil {
			log.Printf("[scheduler] Failed to store dry run details for %s: %v", taskID, saveErr)
		}
	} else {
		_ = s.configManager.SaveDryRunDetails(taskID, nil)
	}

	now := time.Now().UTC()
	// Load+mutate+save under the manager's lock so concurrent writers (other
	// tasks, token refreshes) cannot lose this update or be overwritten by it.
	if updErr := s.configManager.Update(func(settings *config.Settings) error {
		for i := range settings.ScheduledTasks.Tasks {
			if settings.ScheduledTasks.Tasks[i].ID == taskID {
				settings.ScheduledTasks.Tasks[i].LastRunAt = &now
				settings.ScheduledTasks.Tasks[i].ItemsImported = result.Count
				if err == nil && !result.DryRun && result.Config != nil {
					if settings.ScheduledTasks.Tasks[i].Config == nil {
						settings.ScheduledTasks.Tasks[i].Config = make(map[string]string)
					}
					for key, value := range result.Config {
						settings.ScheduledTasks.Tasks[i].Config[key] = value
					}
				}

				settings.ScheduledTasks.Tasks[i].HasDryRunDetails = result.DryRun

				if err != nil {
					settings.ScheduledTasks.Tasks[i].LastStatus = config.ScheduledTaskStatusError
					settings.ScheduledTasks.Tasks[i].LastError = err.Error()
					log.Printf("[scheduler] Task %s failed: %v", taskID, err)
				} else {
					settings.ScheduledTasks.Tasks[i].LastStatus = config.ScheduledTaskStatusSuccess
					settings.ScheduledTasks.Tasks[i].LastError = ""
					if result.DryRun {
						log.Printf("[scheduler] Task %s dry run completed: %d items to add, %d items to remove", taskID, len(result.ToAdd), len(result.ToRemove))
					} else {
						log.Printf("[scheduler] Task %s completed successfully, processed %d changes", taskID, result.Count)
					}
				}

				// Auto-disable "once" tasks after completion
				if settings.ScheduledTasks.Tasks[i].Frequency == config.ScheduledTaskFrequencyOnce {
					settings.ScheduledTasks.Tasks[i].Enabled = false
					log.Printf("[scheduler] Auto-disabled one-time task %s", taskID)
				}
				break
			}
		}

		return nil
	}); updErr != nil {
		log.Printf("[scheduler] Failed to save task status: %v", updErr)
	}
}

// RunTaskNow triggers immediate execution of a task
func (s *Service) RunTaskNow(taskID string, fullSync ...bool) error {
	settings, err := s.configManager.Load()
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	for _, task := range settings.ScheduledTasks.Tasks {
		if task.ID == taskID {
			if len(fullSync) > 0 && fullSync[0] {
				var err error
				task, err = prepareFullSync(task)
				if err != nil {
					return err
				}
			}
			if !s.startTask(task) {
				return errors.New("task is already running")
			}
			return nil
		}
	}

	return errors.New("task not found")
}

// GetTaskStatus returns all tasks with their current status
// Running tasks will have their status overridden to "running"
func (s *Service) GetTaskStatus() []config.ScheduledTask {
	settings, err := s.configManager.Load()
	if err != nil {
		return nil
	}

	s.taskMu.RLock()
	defer s.taskMu.RUnlock()

	tasks := make([]config.ScheduledTask, len(settings.ScheduledTasks.Tasks))
	for i, task := range settings.ScheduledTasks.Tasks {
		tasks[i] = task
		if s.taskRunning[task.ID] {
			tasks[i].LastStatus = config.ScheduledTaskStatusRunning
			tasks[i].LastError = ""
		}
	}

	return tasks
}

// IsTaskRunning checks if a specific task is currently running
func (s *Service) IsTaskRunning(taskID string) bool {
	s.taskMu.RLock()
	defer s.taskMu.RUnlock()
	return s.taskRunning[taskID]
}

// SetEPGService sets the EPG service for scheduled EPG refresh tasks.
func (s *Service) SetEPGService(epgService *epg.Service) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epgService = epgService
}

// SetBackupService sets the backup service for scheduled backup tasks.
func (s *Service) SetBackupService(backupService *backup.Service) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.backupService = backupService
}

// SetHistoryService sets the history service for scheduled history sync tasks.
func (s *Service) SetHistoryService(historyService *history.Service) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyService = historyService
}

// SetMetadataService sets the metadata service for scheduled history sync tasks.
func (s *Service) SetMetadataService(metadataService schedulerMetadataService) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataService = metadataService
}

// SetSimklClient sets the Simkl client for scheduled Simkl sync tasks.
func (s *Service) SetSimklClient(simklClient *simkl.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.simklClient = simklClient
}

// SetScrobClient sets the client used for self-hosted Scrob history tasks.
func (s *Service) SetScrobClient(scrobClient *scrob.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scrobClient = scrobClient
}

// SetPrewarmService sets the prewarm service for scheduled prewarm tasks.
func (s *Service) SetPrewarmService(prewarmService *prewarm.Service) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prewarmService = prewarmService
}

// SetJellyfinClient sets the Jellyfin client for scheduled Jellyfin sync tasks.
func (s *Service) SetJellyfinClient(jellyfinClient *jellyfin.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jellyfinClient = jellyfinClient
}

// SetUsersService sets the users service for validating and resolving profile IDs.
func (s *Service) SetUsersService(usersService schedulerUsersProvider) {
	s.mu.Lock()
	s.usersService = usersService
	s.mu.Unlock()

	if err := s.migrateLegacyDefaultTaskProfiles(); err != nil {
		log.Printf("[scheduler] Failed to migrate legacy scheduled task profile references: %v", err)
	}
}

// migrateLegacyDefaultTaskProfiles replaces legacy "default" task references
// with a concrete profile ID. This is deliberately a one-time persisted
// migration: runtime task execution must never silently follow a different
// profile after the configured profile is deleted.
func (s *Service) migrateLegacyDefaultTaskProfiles() error {
	s.mu.RLock()
	usersService := s.usersService
	s.mu.RUnlock()
	if usersService == nil || usersService.Exists(models.DefaultUserID) {
		return nil
	}

	users := usersService.ListAll()
	var replacementID string
	if len(users) == 1 {
		replacementID = users[0].ID
	} else {
		for _, user := range users {
			if user.Name != models.DefaultUserName {
				continue
			}
			if replacementID != "" {
				return nil
			}
			replacementID = user.ID
		}
	}
	if replacementID == "" {
		return nil
	}

	return s.configManager.Update(func(settings *config.Settings) error {
		changed := false
		for i := range settings.ScheduledTasks.Tasks {
			task := &settings.ScheduledTasks.Tasks[i]
			if strings.TrimSpace(task.Config["profileId"]) != models.DefaultUserID {
				continue
			}
			task.Config["profileId"] = replacementID
			changed = true
			log.Printf("[scheduler] Migrated task %q profile id from %q to %q", task.Name, models.DefaultUserID, replacementID)
		}
		if !changed {
			return config.ErrNoChange
		}
		return nil
	})
}

func (s *Service) resolveTaskProfileID(task config.ScheduledTask) (string, error) {
	profileID := strings.TrimSpace(task.Config["profileId"])
	if profileID == "" {
		return "", errors.New("missing profileId in task config")
	}
	return s.resolveProfileID(profileID)
}

func (s *Service) resolveProfileID(profileID string) (string, error) {
	s.mu.RLock()
	usersService := s.usersService
	s.mu.RUnlock()

	if usersService == nil {
		return profileID, nil
	}

	if usersService.Exists(profileID) {
		return profileID, nil
	}

	return "", fmt.Errorf("profile %q not found", profileID)
}

// executePlexWatchlistSync syncs a Plex watchlist to/from a profile
func (s *Service) executePlexWatchlistSync(task config.ScheduledTask) (SyncResult, error) {
	plexAccountID := task.Config["plexAccountId"]
	profileID, err := s.resolveTaskProfileID(task)

	if plexAccountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing plexAccountId or profileId in task config")
	}
	if err != nil {
		return SyncResult{}, err
	}

	// Read sync options with defaults
	syncDirection := task.Config["syncDirection"]
	if syncDirection == "" {
		syncDirection = "source_to_target"
	}
	deleteBehavior := task.Config["deleteBehavior"]
	if deleteBehavior == "" {
		deleteBehavior = "additive"
	}
	conflictResolution := task.Config["conflictResolution"]
	if conflictResolution == "" {
		conflictResolution = "source_wins"
	}
	dryRun := task.Config["dryRun"] == "true"

	if dryRun {
		log.Printf("[scheduler] DRY RUN mode enabled - no changes will be made")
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

	// Build sync source identifier for tracking
	syncSource := fmt.Sprintf("plex:%s:%s", plexAccountID, task.ID)

	switch syncDirection {
	case "source_to_target":
		result, err := s.syncPlexToLocal(plexAccount.AuthToken, profileID, syncSource, deleteBehavior, dryRun)
		return result, plexAuthError(err)
	case "target_to_source":
		result, err := s.syncLocalToPlex(plexAccount.AuthToken, profileID, syncSource, deleteBehavior, watchlistSyncSince(task), dryRun)
		return result, plexAuthError(err)
	case "bidirectional":
		result, err := s.syncBidirectional(plexAccount.AuthToken, profileID, syncSource, deleteBehavior, conflictResolution, watchlistSyncSince(task), dryRun)
		return result, plexAuthError(err)
	default:
		return SyncResult{}, fmt.Errorf("unknown sync direction: %s", syncDirection)
	}
}

func plexAuthError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "401 Unauthorized") || strings.Contains(msg, "Invalid token") || strings.Contains(msg, "could not be authenticated") {
		return fmt.Errorf("Plex account authentication failed; reconnect the Plex account in Tools before running this task again: %w", err)
	}
	return err
}

func logWatchlistImportError(source, title string, err error) {
	if errors.Is(err, watchlist.ErrTombstoned) {
		log.Printf("[scheduler] Skipped %s from %s: explicitly removed from local watchlist", title, source)
		return
	}
	log.Printf("[scheduler] Failed to import %s from %s: %v", title, source, err)
}
