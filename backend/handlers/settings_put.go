package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"novastream/config"
)

// preserveRedactedFields restores the real credential from existing settings
// whenever the incoming value equals the redaction placeholder. This prevents
// save-back of redacted values from overwriting real secrets.
func preserveRedactedFields(incoming *config.Settings, existing *config.Settings) {
	restore := func(newVal *string, oldVal string) {
		if *newVal == redactedPlaceholder {
			*newVal = oldVal
		}
	}

	// Server
	restore(&incoming.Server.HomepageAPIKey, existing.Server.HomepageAPIKey)

	// List entries are matched by identity (ID, or the endpoint the secret is
	// sent to), never by position: a reordered list must not move a secret to
	// another entry, and an entry whose host/URL changed must not silently keep
	// sending the old secret to the new endpoint. Unmatched placeholders clear.
	restoreMatched(incoming.Usenet, existing.Usenet,
		func(in *config.UsenetSettings, old config.UsenetSettings) { restore(&in.Password, old.Password) },
		func(u config.UsenetSettings) string { return endpointKey(u.Host, u.Username, u.Name) },
		func(u config.UsenetSettings) string { return endpointKey(u.Host, u.Username) })
	restoreMatched(incoming.UsenetEngines, existing.UsenetEngines,
		func(in *config.UsenetEngineSettings, old config.UsenetEngineSettings) {
			restore(&in.APIKey, old.APIKey)
			restore(&in.Password, old.Password)
			restore(&in.WebDAVPassword, old.WebDAVPassword)
		},
		func(e config.UsenetEngineSettings) string {
			return endpointKey(e.Type, e.BaseURL, e.WebDAVBaseURL, e.Name)
		},
		func(e config.UsenetEngineSettings) string { return endpointKey(e.Type, e.BaseURL, e.WebDAVBaseURL) })
	restoreMatched(incoming.Indexers, existing.Indexers,
		func(in *config.IndexerConfig, old config.IndexerConfig) { restore(&in.APIKey, old.APIKey) },
		func(ix config.IndexerConfig) string { return endpointKey(ix.URL, ix.Name) },
		func(ix config.IndexerConfig) string { return endpointKey(ix.URL) })
	scraperKey := func(withName bool) func(config.TorrentScraperConfig) string {
		return func(sc config.TorrentScraperConfig) string {
			name := ""
			if withName {
				name = sc.Name
			}
			if strings.EqualFold(strings.TrimSpace(sc.Type), "stremio-direct") {
				// The URL itself is redacted for stremio-direct.
				return endpointKey(sc.Type, name)
			}
			return endpointKey(sc.Type, sc.URL, name)
		}
	}
	restoreMatched(incoming.TorrentScrapers, existing.TorrentScrapers,
		func(in *config.TorrentScraperConfig, old config.TorrentScraperConfig) {
			restore(&in.APIKey, old.APIKey)
			if strings.EqualFold(strings.TrimSpace(in.Type), "stremio-direct") {
				restore(&in.URL, old.URL)
			}
		},
		scraperKey(true), scraperKey(false))

	// Metadata
	restore(&incoming.Metadata.TVDBAPIKey, existing.Metadata.TVDBAPIKey)
	restore(&incoming.Metadata.TMDBAPIKey, existing.Metadata.TMDBAPIKey)
	if strings.EqualFold(strings.TrimSpace(incoming.Metadata.AIProvider), "ollama") && !strings.EqualFold(strings.TrimSpace(existing.Metadata.AIProvider), "ollama") && (incoming.Metadata.AIAPIKey == redactedPlaceholder || incoming.Metadata.AIAPIKey == existing.Metadata.AIAPIKey) {
		incoming.Metadata.AIAPIKey = ""
	} else {
		restore(&incoming.Metadata.AIAPIKey, existing.Metadata.AIAPIKey)
	}
	restore(&incoming.Metadata.GeminiAPIKey, existing.Metadata.GeminiAPIKey)
	restore(&incoming.Playback.YouTubeProxyURL, existing.Playback.YouTubeProxyURL)
	restore(&incoming.Playback.Thumbnails.SeekrAPIKey, existing.Playback.Thumbnails.SeekrAPIKey)

	// WebDAV
	restore(&incoming.WebDAV.Password, existing.WebDAV.Password)

	// Debrid providers
	restoreMatched(incoming.Streaming.DebridProviders, existing.Streaming.DebridProviders,
		func(in *config.DebridProviderSettings, old config.DebridProviderSettings) {
			restore(&in.APIKey, old.APIKey)
			restore(&in.ProxyURL, old.ProxyURL)
		},
		func(d config.DebridProviderSettings) string { return endpointKey(d.Provider, d.Name) },
		func(d config.DebridProviderSettings) string { return endpointKey(d.Provider) })

	// SABnzbd
	restore(&incoming.SABnzbd.FallbackAPIKey, existing.SABnzbd.FallbackAPIKey)

	// Subtitles
	restore(&incoming.Subtitles.OpenSubtitlesPassword, existing.Subtitles.OpenSubtitlesPassword)
	restore(&incoming.Subtitles.SubDLAPIKey, existing.Subtitles.SubDLAPIKey)
	restore(&incoming.Subtitles.SubSourceAPIKey, existing.Subtitles.SubSourceAPIKey)

	// MDBList
	restore(&incoming.MDBList.APIKey, existing.MDBList.APIKey)
	restoreMatched(incoming.MDBList.Accounts, existing.MDBList.Accounts,
		func(in *config.MDBListAccount, old config.MDBListAccount) { restore(&in.APIKey, old.APIKey) },
		func(a config.MDBListAccount) string { return endpointKey(a.ID) })
	for i := range incoming.PublicMetaDB.Accounts {
		for _, old := range existing.PublicMetaDB.Accounts {
			if incoming.PublicMetaDB.Accounts[i].ID == old.ID {
				restore(&incoming.PublicMetaDB.Accounts[i].APIKey, old.APIKey)
				break
			}
		}
	}

	// Trakt (legacy fields + account-level tokens)
	restore(&incoming.Trakt.ClientSecret, existing.Trakt.ClientSecret)
	restore(&incoming.Trakt.AccessToken, existing.Trakt.AccessToken)
	restore(&incoming.Trakt.RefreshToken, existing.Trakt.RefreshToken)
	restoreMatched(incoming.Trakt.Accounts, existing.Trakt.Accounts,
		func(in *config.TraktAccount, old config.TraktAccount) {
			restore(&in.ClientSecret, old.ClientSecret)
			restore(&in.AccessToken, old.AccessToken)
			restore(&in.RefreshToken, old.RefreshToken)
		},
		func(a config.TraktAccount) string { return endpointKey(a.ID) })

	// Simkl account credentials
	restoreMatched(incoming.Simkl.Accounts, existing.Simkl.Accounts,
		func(in *config.SimklAccount, old config.SimklAccount) {
			restore(&in.ClientSecret, old.ClientSecret)
			restore(&in.AccessToken, old.AccessToken)
			restore(&in.RefreshToken, old.RefreshToken)
		},
		func(a config.SimklAccount) string { return endpointKey(a.ID) })

	// Self-hosted Scrob credentials
	restoreMatched(incoming.Scrob.Accounts, existing.Scrob.Accounts,
		func(in *config.ScrobAccount, old config.ScrobAccount) {
			restore(&in.APIKey, old.APIKey)
			restore(&in.Password, old.Password)
			restore(&in.TOTPSecret, old.TOTPSecret)
		},
		func(a config.ScrobAccount) string { return endpointKey(a.ID, a.BaseURL) })

	// Plex (legacy field + account-level tokens)
	restore(&incoming.Plex.AuthToken, existing.Plex.AuthToken)
	restoreMatched(incoming.Plex.Accounts, existing.Plex.Accounts,
		func(in *config.PlexAccount, old config.PlexAccount) { restore(&in.AuthToken, old.AuthToken) },
		func(a config.PlexAccount) string { return endpointKey(a.ID) })

	// Jellyfin account tokens
	restoreMatched(incoming.Jellyfin.Accounts, existing.Jellyfin.Accounts,
		func(in *config.JellyfinAccount, old config.JellyfinAccount) { restore(&in.Token, old.Token) },
		func(a config.JellyfinAccount) string { return endpointKey(a.ID, a.ServerURL) })

	// Live provider URLs and credentials
	restore(&incoming.Live.PlaylistURL, existing.Live.PlaylistURL)
	restore(&incoming.Live.ManifestURL, existing.Live.ManifestURL)
	restore(&incoming.Live.ProxyURL, existing.Live.ProxyURL)
	restore(&incoming.Live.HDHomeRunGuideEmail, existing.Live.HDHomeRunGuideEmail)
	restore(&incoming.Live.HDHomeRunGuideDeviceIDs, existing.Live.HDHomeRunGuideDeviceIDs)
	restore(&incoming.Live.XtreamHost, existing.Live.XtreamHost)
	restore(&incoming.Live.XtreamUsername, existing.Live.XtreamUsername)
	restore(&incoming.Live.XtreamPassword, existing.Live.XtreamPassword)
	restore(&incoming.Live.StalkerPortalURL, existing.Live.StalkerPortalURL)
	restore(&incoming.Live.StalkerMAC, existing.Live.StalkerMAC)
	restore(&incoming.Live.StalkerSerialNumber, existing.Live.StalkerSerialNumber)
	restore(&incoming.Live.StalkerDeviceID, existing.Live.StalkerDeviceID)
	restore(&incoming.Live.StalkerDeviceID2, existing.Live.StalkerDeviceID2)
	restore(&incoming.Live.StalkerSignature, existing.Live.StalkerSignature)
	restore(&incoming.Live.EPG.XmltvUrl, existing.Live.EPG.XmltvUrl)
	for i := range incoming.Live.EPG.Sources {
		if i < len(existing.Live.EPG.Sources) {
			restore(&incoming.Live.EPG.Sources[i].URL, existing.Live.EPG.Sources[i].URL)
		}
	}
	for i := range incoming.Live.Sources {
		if i < len(existing.Live.Sources) {
			restore(&incoming.Live.Sources[i].PlaylistURL, existing.Live.Sources[i].PlaylistURL)
			restore(&incoming.Live.Sources[i].ManifestURL, existing.Live.Sources[i].ManifestURL)
			restore(&incoming.Live.Sources[i].ProxyURL, existing.Live.Sources[i].ProxyURL)
			restore(&incoming.Live.Sources[i].HDHomeRunGuideEmail, existing.Live.Sources[i].HDHomeRunGuideEmail)
			restore(&incoming.Live.Sources[i].HDHomeRunGuideDeviceIDs, existing.Live.Sources[i].HDHomeRunGuideDeviceIDs)
			restore(&incoming.Live.Sources[i].XtreamHost, existing.Live.Sources[i].XtreamHost)
			restore(&incoming.Live.Sources[i].XtreamUsername, existing.Live.Sources[i].XtreamUsername)
			restore(&incoming.Live.Sources[i].XtreamPassword, existing.Live.Sources[i].XtreamPassword)
			restore(&incoming.Live.Sources[i].StalkerPortalURL, existing.Live.Sources[i].StalkerPortalURL)
			restore(&incoming.Live.Sources[i].StalkerMAC, existing.Live.Sources[i].StalkerMAC)
			restore(&incoming.Live.Sources[i].StalkerSerialNumber, existing.Live.Sources[i].StalkerSerialNumber)
			restore(&incoming.Live.Sources[i].StalkerDeviceID, existing.Live.Sources[i].StalkerDeviceID)
			restore(&incoming.Live.Sources[i].StalkerDeviceID2, existing.Live.Sources[i].StalkerDeviceID2)
			restore(&incoming.Live.Sources[i].StalkerSignature, existing.Live.Sources[i].StalkerSignature)
			restore(&incoming.Live.Sources[i].EPG.XmltvUrl, existing.Live.Sources[i].EPG.XmltvUrl)
			for j := range incoming.Live.Sources[i].EPG.Sources {
				if j < len(existing.Live.Sources[i].EPG.Sources) {
					restore(&incoming.Live.Sources[i].EPG.Sources[j].URL, existing.Live.Sources[i].EPG.Sources[j].URL)
				}
			}
		}
	}
	for i := range incoming.Live.PlaylistSources {
		if i < len(existing.Live.PlaylistSources) {
			restore(&incoming.Live.PlaylistSources[i].PlaylistURL, existing.Live.PlaylistSources[i].PlaylistURL)
			restore(&incoming.Live.PlaylistSources[i].ManifestURL, existing.Live.PlaylistSources[i].ManifestURL)
			restore(&incoming.Live.PlaylistSources[i].ProxyURL, existing.Live.PlaylistSources[i].ProxyURL)
			restore(&incoming.Live.PlaylistSources[i].HDHomeRunGuideEmail, existing.Live.PlaylistSources[i].HDHomeRunGuideEmail)
			restore(&incoming.Live.PlaylistSources[i].HDHomeRunGuideDeviceIDs, existing.Live.PlaylistSources[i].HDHomeRunGuideDeviceIDs)
			restore(&incoming.Live.PlaylistSources[i].XtreamHost, existing.Live.PlaylistSources[i].XtreamHost)
			restore(&incoming.Live.PlaylistSources[i].XtreamUsername, existing.Live.PlaylistSources[i].XtreamUsername)
			restore(&incoming.Live.PlaylistSources[i].XtreamPassword, existing.Live.PlaylistSources[i].XtreamPassword)
			restore(&incoming.Live.PlaylistSources[i].StalkerPortalURL, existing.Live.PlaylistSources[i].StalkerPortalURL)
			restore(&incoming.Live.PlaylistSources[i].StalkerMAC, existing.Live.PlaylistSources[i].StalkerMAC)
			restore(&incoming.Live.PlaylistSources[i].StalkerSerialNumber, existing.Live.PlaylistSources[i].StalkerSerialNumber)
			restore(&incoming.Live.PlaylistSources[i].StalkerDeviceID, existing.Live.PlaylistSources[i].StalkerDeviceID)
			restore(&incoming.Live.PlaylistSources[i].StalkerDeviceID2, existing.Live.PlaylistSources[i].StalkerDeviceID2)
			restore(&incoming.Live.PlaylistSources[i].StalkerSignature, existing.Live.PlaylistSources[i].StalkerSignature)
			restore(&incoming.Live.PlaylistSources[i].EPG.XmltvUrl, existing.Live.PlaylistSources[i].EPG.XmltvUrl)
			for j := range incoming.Live.PlaylistSources[i].EPG.Sources {
				if j < len(existing.Live.PlaylistSources[i].EPG.Sources) {
					restore(&incoming.Live.PlaylistSources[i].EPG.Sources[j].URL, existing.Live.PlaylistSources[i].EPG.Sources[j].URL)
				}
			}
		}
	}

	// Database URL
	restore(&incoming.Database.URL, existing.Database.URL)
}

func (h *SettingsHandler) PutSettings(w http.ResponseWriter, r *http.Request) {
	// Load old settings to detect new EPG sources
	oldSettings, _ := h.Manager.Load()

	var s config.Settings
	dec := json.NewDecoder(r.Body)
	// Allow unknown fields for backward compatibility with old configs
	if err := dec.Decode(&s); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Older clients omit sports update controls. Preserve the saved selection so
	// normalization cannot re-enable background work during an unrelated save.
	keepSportsEnabled := s.Sports.Enabled == nil
	keepSportsLeagues := s.Sports.EnabledLeagues == nil
	if keepSportsEnabled {
		s.Sports.Enabled = oldSettings.Sports.Enabled
	}
	if keepSportsLeagues {
		s.Sports.EnabledLeagues = oldSettings.Sports.EnabledLeagues
	}
	// A client that omits usenetPool, or values in it, keeps what is saved.
	sentUsenetPool := s.UsenetPool
	s.UsenetPool = sentUsenetPool.KeepOmitted(oldSettings.UsenetPool)

	// The Jellyfin bridge is configured on the Integrations page (which
	// applies changes live); a settings-page save keeps what is stored.
	s.JellyfinBridge = oldSettings.JellyfinBridge
	s.PlexBridge = oldSettings.PlexBridge // likewise
	// Quality presets are configured on their own page (selection, picker
	// offer, sources); a settings-page save sends back what it loaded, so
	// it keeps what is stored, including the presets' sync task.
	s.QualityPresets = oldSettings.QualityPresets
	keepQualityPresetSyncTask(&s, &oldSettings)

	// An explicit navigation choice is not a legacy list requiring migration.
	if len(s.Display.NavigationTabVisibility) > 0 {
		s.UI.NavigationTabVisibilityIncludesSports = true
	}

	// Restore real credentials when the incoming value is the redaction placeholder.
	// This prevents non-master users from accidentally overwriting secrets when they
	// save settings that were returned with redacted values.
	preserveRedactedFields(&s, &oldSettings)
	if err := s.Server.NormalizeAllowedPrivateMediaOrigins(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if err := s.Server.NormalizeExternalBackendURL(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if err := s.Transmux.NormalizeHardwareAcceleration(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if err := validateConfigFilterTerms("filtering", &s.Filtering); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	// A client that omits the recordings' default keep keeps the saved one.
	if strings.TrimSpace(s.Live.RecordingStorage.DefaultKeep.Mode) == "" {
		s.Live.RecordingStorage.DefaultKeep = oldSettings.Live.RecordingStorage.DefaultKeep
	}
	defaultKeep, err := normalizeRecordingDefaultKeep(s.Live.RecordingStorage.DefaultKeep)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "live.recordingStorage.defaultKeep: " + err.Error()})
		return
	}
	s.Live.RecordingStorage.DefaultKeep = defaultKeep

	if err := expandProwlarrSources(r.Context(), &s); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Auto-create/remove scheduled tasks based on feature settings
	h.EnsureEPGTaskForGuide(&s, "settings PUT")
	h.ensurePlaylistTaskIfConfigured(&s)

	// The posted settings replace what is stored, but under the save lock and
	// with the sections this page keeps taken from the current file, so a
	// concurrent writer's changes to them (bridge, presets, sync task) survive.
	if err := h.Manager.Update(func(cur *config.Settings) error {
		if keepSportsEnabled {
			s.Sports.Enabled = cur.Sports.Enabled
		}
		if keepSportsLeagues {
			s.Sports.EnabledLeagues = cur.Sports.EnabledLeagues
		}
		s.UsenetPool = sentUsenetPool.KeepOmitted(cur.UsenetPool)
		s.JellyfinBridge = cur.JellyfinBridge
		s.PlexBridge = cur.PlexBridge
		s.QualityPresets = cur.QualityPresets
		keepQualityPresetSyncTask(&s, cur)
		*cur = s
		return nil
	}); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Clear prepared selections when resolution strategy, ranking, filtering, or
	// other selection-affecting settings change.
	if shouldClearPrequeueForGlobalSettingsChange(oldSettings, s) {
		if h.PrequeueStore != nil {
			log.Printf("[settings] prequeue-affecting settings changed, clearing prequeue cache")
			h.PrequeueStore.DeleteAll()
		}
		if h.SearchCache != nil {
			log.Printf("[settings] ranking/filtering-related settings changed, clearing search results cache")
			h.SearchCache.ClearSearchCache()
		}
	}

	// Recordings that follow the default keep follow a change at once.
	if h.RecordingDefaultKeepChanged != nil {
		if previous, _ := normalizeRecordingDefaultKeep(oldSettings.Live.RecordingStorage.DefaultKeep); previous != s.Live.RecordingStorage.DefaultKeep {
			h.RecordingDefaultKeepChanged()
		}
	}

	// Strip redundant per-profile and per-client overrides
	if h.UserSettingsService != nil {
		go h.UserSettingsService.StripRedundantOverrides(s, h.ClientsLister, h.ClientSettingsBatch)
	}

	// Hot reload services that need it
	h.reloadServices(s)

	// Auto-refresh EPG if new sources were added
	h.triggerEPGRefreshIfNewSources(oldSettings, s)

	// Redact credentials before returning — secrets are write-only
	redactSettings(&s)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(s)
}

type prowlarrIndexerInfo struct {
	ID             int    `json:"id"`
	Name           string `json:"name"`
	Protocol       string `json:"protocol"`
	Enable         bool   `json:"enable"`
	SupportsSearch bool   `json:"supportsSearch"`
}
