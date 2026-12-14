package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
	"novastream/internal/pool"
	"novastream/services/metadata"
)

func expandProwlarrSources(ctx context.Context, s *config.Settings) error {
	cache := make(map[string][]prowlarrIndexerInfo)
	getIndexers := func(baseURL, apiKey string) ([]prowlarrIndexerInfo, error) {
		key := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "\x00" + strings.TrimSpace(apiKey)
		if indexers, ok := cache[key]; ok {
			return indexers, nil
		}
		indexers, err := fetchProwlarrIndexers(ctx, baseURL, apiKey)
		if err != nil {
			return nil, err
		}
		cache[key] = indexers
		return indexers, nil
	}

	expandedIndexers := make([]config.IndexerConfig, 0, len(s.Indexers))
	for _, idx := range s.Indexers {
		if strings.ToLower(strings.TrimSpace(idx.Type)) != "prowlarr" {
			expandedIndexers = append(expandedIndexers, idx)
			continue
		}
		if isProwlarrPerIndexerURL(idx.URL) {
			idx.Type = "newznab"
			expandedIndexers = append(expandedIndexers, idx)
			continue
		}
		indexers, err := getIndexers(idx.URL, idx.APIKey)
		if err != nil {
			return fmt.Errorf("expand Prowlarr usenet indexer %q: %w", displayName(idx.Name, "Prowlarr"), err)
		}
		added := 0
		for _, pi := range indexers {
			if !shouldUseProwlarrIndexer(pi, "usenet") {
				continue
			}
			expandedIndexers = append(expandedIndexers, config.IndexerConfig{
				Name:       prowlarrGeneratedName(idx.Name, pi.Name),
				URL:        joinProwlarrIndexerURL(idx.URL, pi.ID),
				APIKey:     idx.APIKey,
				Type:       "newznab",
				Categories: idx.Categories,
				Enabled:    idx.Enabled,
				UserAgent:  idx.UserAgent,
			})
			added++
		}
		if added == 0 {
			return fmt.Errorf("expand Prowlarr usenet indexer %q: no enabled usenet indexers with search support were found", displayName(idx.Name, "Prowlarr"))
		}
	}
	s.Indexers = expandedIndexers

	expandedScrapers := make([]config.TorrentScraperConfig, 0, len(s.TorrentScrapers))
	for _, scraper := range s.TorrentScrapers {
		if strings.ToLower(strings.TrimSpace(scraper.Type)) != "prowlarr" || isProwlarrPerIndexerURL(scraper.URL) {
			expandedScrapers = append(expandedScrapers, scraper)
			continue
		}
		indexers, err := getIndexers(scraper.URL, scraper.APIKey)
		if err != nil {
			return fmt.Errorf("expand Prowlarr torrent source %q: %w", displayName(scraper.Name, "Prowlarr"), err)
		}
		added := 0
		for _, pi := range indexers {
			if !shouldUseProwlarrIndexer(pi, "torrent") {
				continue
			}
			expandedScrapers = append(expandedScrapers, config.TorrentScraperConfig{
				Name:              prowlarrGeneratedName(scraper.Name, pi.Name),
				Type:              "prowlarr",
				URL:               joinProwlarrIndexerURL(scraper.URL, pi.ID),
				APIKey:            scraper.APIKey,
				Options:           scraper.Options,
				Enabled:           scraper.Enabled,
				SkipNameFiltering: scraper.SkipNameFiltering,
				Config:            scraper.Config,
			})
			added++
		}
		if added == 0 {
			return fmt.Errorf("expand Prowlarr torrent source %q: no enabled torrent indexers with search support were found", displayName(scraper.Name, "Prowlarr"))
		}
	}
	s.TorrentScrapers = expandedScrapers

	return nil
}

func fetchProwlarrIndexers(ctx context.Context, baseURL, apiKey string) ([]prowlarrIndexerInfo, error) {
	baseURL = strings.TrimSpace(baseURL)
	apiKey = strings.TrimSpace(apiKey)
	if baseURL == "" {
		return nil, fmt.Errorf("base URL is required")
	}
	if apiKey == "" {
		return nil, fmt.Errorf("API key is required")
	}

	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid base URL %q", baseURL)
	}
	u.Path = path.Join(u.Path, "/api/v1/indexer")
	u.RawQuery = ""
	u.Fragment = ""

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := apiusage.Do(http.DefaultClient, "Prowlarr", "Indexer discovery", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("Prowlarr discovery failed: %s", msg)
	}

	var indexers []prowlarrIndexerInfo
	if err := json.NewDecoder(resp.Body).Decode(&indexers); err != nil {
		return nil, fmt.Errorf("decode Prowlarr indexers: %w", err)
	}
	return indexers, nil
}

func shouldUseProwlarrIndexer(idx prowlarrIndexerInfo, protocol string) bool {
	return idx.ID > 0 &&
		idx.Enable &&
		idx.SupportsSearch &&
		strings.EqualFold(strings.TrimSpace(idx.Protocol), protocol)
}

func isProwlarrPerIndexerURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return false
	}
	last := parts[len(parts)-1]
	if strings.EqualFold(last, "api") && len(parts) > 1 {
		last = parts[len(parts)-2]
	}
	id, err := strconv.Atoi(last)
	return err == nil && id > 0
}

func joinProwlarrIndexerURL(baseURL string, id int) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/" + strconv.Itoa(id)
}

func prowlarrGeneratedName(prefix, indexerName string) string {
	indexerName = strings.TrimSpace(indexerName)
	if indexerName == "" {
		indexerName = "Indexer"
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" || strings.EqualFold(prefix, "prowlarr") {
		prefix = "Prowlarr"
	}
	return prefix + " - " + indexerName
}

func displayName(name, fallback string) string {
	if strings.TrimSpace(name) == "" {
		return fallback
	}
	return strings.TrimSpace(name)
}

// reloadServices reloads services that cache configuration at startup
func (h *SettingsHandler) reloadServices(s config.Settings) {
	// Reload NNTP connection pool with new usenet providers
	if h.PoolManager != nil {
		pool.SetLoadMode(h.PoolManager, s.UsenetPool.LoadMode)
		providers := config.ToNNTPProviders(s.Usenet)
		if err := h.PoolManager.SetProviders(providers); err != nil {
			log.Printf("[settings] failed to reload usenet pool: %v", err)
		} else {
			log.Printf("[settings] reloaded usenet pool with %d provider(s)", len(providers))
		}
	}

	// Reload metadata service with new API keys
	if h.MetadataService != nil {
		h.MetadataService.SetYTDLPProxyURL(s.Playback.YouTubeProxyURL)
		h.MetadataService.SetAllowAdultSearch(s.Metadata.AllowAdultSearch)
		h.MetadataService.UpdateAPIKeys(s.Metadata.TVDBAPIKey, s.Metadata.TMDBAPIKey, s.Metadata.EffectivePrimaryLanguage(), metadata.AIConfig{
			Provider: s.Metadata.AIProvider,
			APIKey:   s.Metadata.AIAPIKey,
			Model:    s.Metadata.AIModel,
			BaseURL:  s.Metadata.AIBaseURL,
		})
		log.Printf("[settings] reloaded metadata service API keys")

		// Reload MDBList settings (rating sources, API key, enabled state)
		h.MetadataService.UpdateMDBListSettings(metadata.MDBListConfig{
			APIKey:         s.MDBList.APIKey,
			Enabled:        s.MDBList.Enabled,
			EnabledRatings: s.MDBList.EnabledRatings,
		})
		log.Printf("[settings] reloaded MDBList settings (enabled=%v, ratings=%v)", s.MDBList.Enabled, s.MDBList.EnabledRatings)
	}
	if h.MDBListListsClient != nil {
		h.MDBListListsClient.UpdateAPIKey(s.MDBList.APIKey)
	}

	// Reload debrid scrapers (Torrentio, Jackett, etc.)
	if h.DebridSearchService != nil {
		h.DebridSearchService.ReloadScrapers()
	}
}

// ClearMetadataCache clears all cached metadata files and images
func (h *SettingsHandler) ClearMetadataCache(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.MetadataService == nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "metadata service not available"})
		return
	}
	if err := h.MetadataService.ClearCache(); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	log.Printf("[settings] metadata cache cleared by user request")

	// Also clear image cache if available
	if h.ImageHandler != nil {
		if err := h.ImageHandler.ClearCache(); err != nil {
			log.Printf("[settings] warning: failed to clear image cache: %v", err)
		} else {
			log.Printf("[settings] image cache cleared by user request")
		}
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "Metadata and image cache cleared"})
}

type epgGuideConfigSummary struct {
	globalEnabled         bool
	globalXMLTVConfigured bool
	globalSourceCount     int
	globalEnabledSources  int
	sourceEPGConfigured   int
	sourceEPGEnabled      int
	xtreamConfigured      bool
	taskCount             int
}

func summarizeEPGGuideConfig(s *config.Settings) epgGuideConfigSummary {
	summary := epgGuideConfigSummary{
		globalEnabled:         s.Live.EPG.Enabled,
		globalXMLTVConfigured: strings.TrimSpace(s.Live.EPG.XmltvUrl) != "",
		globalSourceCount:     len(s.Live.EPG.Sources),
		xtreamConfigured:      hasEffectiveXtreamEPGConfig(s),
	}
	for _, source := range s.Live.EPG.Sources {
		if source.Enabled {
			summary.globalEnabledSources++
		}
	}
	for _, source := range configuredLivePlaylistSources(s) {
		if strings.TrimSpace(source.EPG.XmltvUrl) != "" || len(source.EPG.Sources) > 0 {
			summary.sourceEPGConfigured++
		}
		if livePlaylistSourceEnabled(source) && source.EPG.Enabled {
			summary.sourceEPGEnabled++
		}
	}
	for _, task := range s.ScheduledTasks.Tasks {
		if task.Type == config.ScheduledTaskTypeEPGRefresh {
			summary.taskCount++
		}
	}
	return summary
}

func (summary epgGuideConfigSummary) hasGuideConfig() bool {
	return summary.globalEnabled ||
		summary.globalXMLTVConfigured ||
		summary.globalSourceCount > 0 ||
		summary.sourceEPGConfigured > 0 ||
		summary.sourceEPGEnabled > 0 ||
		summary.xtreamConfigured
}

func logEPGGuideConfig(reason string, summary epgGuideConfigSummary) {
	log.Printf("[settings] EPG guide config (%s): globalEnabled=%v globalXMLTVConfigured=%v globalSources=%d globalEnabledSources=%d sourceEPGConfigured=%d sourceEPGEnabled=%d xtreamConfigured=%v epgTaskCount=%d",
		reason,
		summary.globalEnabled,
		summary.globalXMLTVConfigured,
		summary.globalSourceCount,
		summary.globalEnabledSources,
		summary.sourceEPGConfigured,
		summary.sourceEPGEnabled,
		summary.xtreamConfigured,
		summary.taskCount,
	)
}

func epgConfigFingerprint(s config.Settings) string {
	var b strings.Builder
	b.WriteString(strconv.FormatBool(s.Live.EPG.Enabled))
	b.WriteString("|")
	b.WriteString(strings.TrimSpace(s.Live.EPG.XmltvUrl))
	b.WriteString(s.Live.Mode)
	b.WriteString(s.Live.HDHomeRunHost)
	b.WriteString("|guide:")
	b.WriteString(s.Live.HDHomeRunGuideEmail)
	b.WriteString(":")
	b.WriteString(s.Live.HDHomeRunGuideDeviceIDs)
	for _, source := range s.Live.EPG.Sources {
		b.WriteString("|g:")
		b.WriteString(source.ID)
		b.WriteString(":")
		b.WriteString(strconv.FormatBool(source.Enabled))
		b.WriteString(":")
		b.WriteString(strings.TrimSpace(source.Type))
		b.WriteString(":")
		b.WriteString(strings.TrimSpace(source.URL))
	}
	for _, source := range configuredLivePlaylistSources(&s) {
		b.WriteString(source.Mode)
		b.WriteString(":")
		b.WriteString(source.HDHomeRunHost)
		b.WriteString("|guide:")
		b.WriteString(source.HDHomeRunGuideEmail)
		b.WriteString(":")
		b.WriteString(source.HDHomeRunGuideDeviceIDs)
		b.WriteString(":")
		b.WriteString("|s:")
		b.WriteString(source.ID)
		b.WriteString(":")
		b.WriteString(strconv.FormatBool(livePlaylistSourceEnabled(source)))
		b.WriteString(":")
		b.WriteString(strconv.FormatBool(source.EPG.Enabled))
		b.WriteString(":")
		b.WriteString(strings.TrimSpace(source.EPG.XmltvUrl))
		for _, epgSource := range source.EPG.Sources {
			b.WriteString(":")
			b.WriteString(epgSource.ID)
			b.WriteString(":")
			b.WriteString(strconv.FormatBool(epgSource.Enabled))
			b.WriteString(":")
			b.WriteString(strings.TrimSpace(epgSource.Type))
			b.WriteString(":")
			b.WriteString(strings.TrimSpace(epgSource.URL))
		}
	}
	return b.String()
}

func livePlaylistSourceEnabled(source config.LivePlaylistSource) bool {
	return source.Enabled == nil || *source.Enabled
}

func configuredLivePlaylistSources(s *config.Settings) []config.LivePlaylistSource {
	if len(s.Live.Sources) > 0 {
		return s.Live.Sources
	}
	return s.Live.PlaylistSources
}

func hasEffectiveXtreamEPGConfig(s *config.Settings) bool {
	sources := configuredLivePlaylistSources(s)
	if len(sources) > 0 {
		for _, source := range sources {
			if !livePlaylistSourceEnabled(source) || !strings.EqualFold(strings.TrimSpace(source.Mode), "xtream") {
				continue
			}
			if strings.TrimSpace(source.XtreamHost) == "" ||
				strings.TrimSpace(source.XtreamUsername) == "" ||
				strings.TrimSpace(source.XtreamPassword) == "" {
				continue
			}
			if s.Live.EPG.Enabled || source.EPG.Enabled {
				return true
			}
		}
		return false
	}
	return s.Live.EPG.Enabled &&
		strings.EqualFold(strings.TrimSpace(s.Live.Mode), "xtream") &&
		strings.TrimSpace(s.Live.XtreamHost) != "" &&
		strings.TrimSpace(s.Live.XtreamUsername) != "" &&
		strings.TrimSpace(s.Live.XtreamPassword) != ""
}

// EnsureQualityPresetSyncTask adds the hourly task that checks quality
// presets for upstream updates (each preset's own schedule decides whether
// it is due). It returns true when the settings changed.
func EnsureQualityPresetSyncTask(s *config.Settings) bool {
	for _, task := range s.ScheduledTasks.Tasks {
		if task.Type == config.ScheduledTaskTypeQualityPresetSync {
			return false
		}
	}
	s.ScheduledTasks.Tasks = append(s.ScheduledTasks.Tasks, config.ScheduledTask{
		ID:         "auto-quality-preset-sync",
		Type:       config.ScheduledTaskTypeQualityPresetSync,
		Name:       "Quality preset updates",
		Enabled:    true,
		Frequency:  config.ScheduledTaskFrequencyHourly,
		Config:     map[string]string{},
		LastStatus: config.ScheduledTaskStatusPending,
		CreatedAt:  time.Now(),
	})
	return true
}
