package handlers

import (
	"context"
	"log"
	"strings"
	"time"

	"novastream/config"
)

// keepQualityPresetSyncTask puts back the quality preset sync task when a
// settings save drops it (a page loaded before the task was added).
func keepQualityPresetSyncTask(s, old *config.Settings) {
	for _, task := range s.ScheduledTasks.Tasks {
		if task.Type == config.ScheduledTaskTypeQualityPresetSync {
			return
		}
	}
	for _, task := range old.ScheduledTasks.Tasks {
		if task.Type == config.ScheduledTaskTypeQualityPresetSync {
			s.ScheduledTasks.Tasks = append(s.ScheduledTasks.Tasks, task)
			return
		}
	}
}

// EnsureEPGTaskForGuide auto-creates an EPG refresh task when guide/EPG
// configuration exists and no EPG refresh task already exists. It also removes
// auto-created EPG tasks when all guide configuration is absent.
func (h *SettingsHandler) EnsureEPGTaskForGuide(s *config.Settings, reason string) bool {
	summary := summarizeEPGGuideConfig(s)
	if h.EPGService != nil && h.EPGService.HasHDHomeRunGuideForSettings(*s) {
		summary.sourceEPGEnabled++
	}
	logEPGGuideConfig(reason, summary)

	if !summary.hasGuideConfig() {
		changed := false
		filtered := s.ScheduledTasks.Tasks[:0]
		for _, task := range s.ScheduledTasks.Tasks {
			if task.Type == config.ScheduledTaskTypeEPGRefresh && strings.Contains(task.ID, "auto") {
				log.Printf("[settings] removing auto-created EPG refresh task (id=%s) because no guide/EPG config is present", task.ID)
				changed = true
				continue
			}
			filtered = append(filtered, task)
		}
		s.ScheduledTasks.Tasks = filtered
		return changed
	}

	// Check if an EPG refresh task already exists
	for _, task := range s.ScheduledTasks.Tasks {
		if task.Type == config.ScheduledTaskTypeEPGRefresh {
			log.Printf("[settings] EPG refresh task already present (reason=%s id=%s enabled=%v frequency=%s status=%s)", reason, task.ID, task.Enabled, task.Frequency, task.LastStatus)
			return false
		}
	}

	// Create default EPG refresh task
	epgTask := config.ScheduledTask{
		ID:         "auto-epg-refresh",
		Type:       config.ScheduledTaskTypeEPGRefresh,
		Name:       "EPG Refresh",
		Enabled:    summary.globalEnabled || summary.sourceEPGEnabled > 0,
		Frequency:  config.ScheduledTaskFrequency12Hours,
		Config:     map[string]string{},
		LastStatus: config.ScheduledTaskStatusPending,
		CreatedAt:  time.Now(),
	}
	s.ScheduledTasks.Tasks = append(s.ScheduledTasks.Tasks, epgTask)
	log.Printf("[settings] auto-created EPG refresh task (reason=%s enabled=%v)", reason, epgTask.Enabled)
	return true
}

// ensurePlaylistTaskIfConfigured auto-creates a playlist refresh task when Live TV is configured
// and no playlist refresh task already exists. Removes auto-created playlist tasks when unconfigured.
func (h *SettingsHandler) ensurePlaylistTaskIfConfigured(s *config.Settings) {
	var liveTVConfigured bool
	for _, src := range configuredLivePlaylistSources(s) {
		if !livePlaylistSourceEnabled(src) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(src.Mode)) {
		case "hdhomerun":
			_, err := config.HDHomeRunURL(src.HDHomeRunHost, "/lineup.m3u")
			liveTVConfigured = err == nil
		case "xtream":
			liveTVConfigured = strings.TrimSpace(src.XtreamHost) != "" && strings.TrimSpace(src.XtreamUsername) != "" && strings.TrimSpace(src.XtreamPassword) != ""
		case "stremio":
			liveTVConfigured = strings.TrimSpace(src.ManifestURL) != ""
		case "stalker":
			liveTVConfigured = strings.TrimSpace(src.StalkerPortalURL) != "" && strings.TrimSpace(src.StalkerMAC) != ""
		default:
			liveTVConfigured = strings.TrimSpace(src.PlaylistURL) != ""
		}
		if liveTVConfigured {
			break
		}
	}
	if !liveTVConfigured {
		switch s.Live.Mode {
		case "hdhomerun":
			_, err := config.HDHomeRunURL(s.Live.HDHomeRunHost, "/lineup.m3u")
			liveTVConfigured = err == nil
		case "m3u":
			liveTVConfigured = strings.TrimSpace(s.Live.PlaylistURL) != ""
		case "xtream":
			liveTVConfigured = strings.TrimSpace(s.Live.XtreamHost) != "" &&
				strings.TrimSpace(s.Live.XtreamUsername) != "" &&
				strings.TrimSpace(s.Live.XtreamPassword) != ""
		case "stalker":
			liveTVConfigured = strings.TrimSpace(s.Live.StalkerPortalURL) != "" && strings.TrimSpace(s.Live.StalkerMAC) != ""
		case "stremio":
			liveTVConfigured = strings.TrimSpace(s.Live.ManifestURL) != ""
		default:
			liveTVConfigured = false
		}
	}

	if !liveTVConfigured {
		// Live TV is not configured - remove any auto-created playlist refresh tasks
		filtered := s.ScheduledTasks.Tasks[:0]
		for _, task := range s.ScheduledTasks.Tasks {
			// Only remove auto-created playlist tasks (ID contains "auto")
			if task.Type == config.ScheduledTaskTypePlaylistRefresh && strings.Contains(task.ID, "auto") {
				log.Printf("[settings] removing auto-created playlist refresh task (id=%s) because Live TV is not configured", task.ID)
				continue
			}
			filtered = append(filtered, task)
		}
		s.ScheduledTasks.Tasks = filtered
		return
	}

	// Check if a playlist refresh task already exists
	for _, task := range s.ScheduledTasks.Tasks {
		if task.Type == config.ScheduledTaskTypePlaylistRefresh {
			return // Task already exists
		}
	}

	// Create default playlist refresh task
	playlistTask := config.ScheduledTask{
		ID:         "auto-playlist-refresh",
		Type:       config.ScheduledTaskTypePlaylistRefresh,
		Name:       "Live TV Playlist Refresh",
		Enabled:    true,
		Frequency:  config.ScheduledTaskFrequencyDaily,
		Config:     map[string]string{},
		LastStatus: config.ScheduledTaskStatusPending,
		CreatedAt:  time.Now(),
	}
	s.ScheduledTasks.Tasks = append(s.ScheduledTasks.Tasks, playlistTask)
	log.Printf("[settings] auto-created playlist refresh task because Live TV is configured")
}

// triggerEPGRefreshIfNewSources triggers an immediate EPG refresh if new sources were added.
// This provides a better UX so users don't have to wait for the scheduled task to run.
func (h *SettingsHandler) triggerEPGRefreshIfNewSources(oldSettings config.Settings, newSettings config.Settings) {
	if h.EPGService == nil {
		return
	}

	newSummary := summarizeEPGGuideConfig(&newSettings)
	if !newSummary.globalEnabled && newSummary.sourceEPGEnabled == 0 {
		log.Printf("[settings] skipping immediate EPG refresh because no enabled guide/EPG config is present")
		return
	}

	// Build a set of old source IDs
	oldSourceIDs := make(map[string]bool)
	for _, src := range oldSettings.Live.EPG.Sources {
		oldSourceIDs[src.ID] = true
	}

	// Check for new sources
	hasNewSources := false
	for _, src := range newSettings.Live.EPG.Sources {
		if src.Enabled && !oldSourceIDs[src.ID] {
			hasNewSources = true
			log.Printf("[settings] detected new EPG source: %s (%s)", src.Name, src.ID)
			break
		}
	}

	// Also check if EPG was just enabled (and has sources or a simple URL configured)
	epgJustEnabled := !oldSettings.Live.EPG.Enabled && newSettings.Live.EPG.Enabled
	hasEPGConfig := len(newSettings.Live.EPG.Sources) > 0 || newSettings.Live.EPG.XmltvUrl != "" ||
		newSummary.xtreamConfigured ||
		newSummary.sourceEPGConfigured > 0
	epgConfigChanged := epgConfigFingerprint(oldSettings) != epgConfigFingerprint(newSettings)

	if hasNewSources || (epgJustEnabled && hasEPGConfig) || epgConfigChanged {
		log.Printf("[settings] triggering immediate EPG refresh due to new configuration")
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if err := h.EPGService.Refresh(ctx); err != nil {
				log.Printf("[settings] auto EPG refresh failed: %v", err)
			} else {
				log.Printf("[settings] auto EPG refresh completed successfully")
			}
		}()
	}
}

// staticURLFor returns the versioned /api/static URL of an embedded asset,
// prefixed with the configured server base path.
func staticURLFor(configManager *config.Manager, file string) string {
	base := ""
	if configManager != nil {
		if settings, err := configManager.Load(); err == nil {
			base = "/" + strings.Trim(settings.Server.BasePath, "/")
			if base == "/" {
				base = ""
			}
		}
	}
	return staticBrandingURL(base, file)
}
