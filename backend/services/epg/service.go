package epg

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"
	"novastream/models"
)

const (
	defaultHTTPTimeout = 120 * time.Second  // XMLTV files can be large
	maxEPGFileSize     = 1024 * 1024 * 1024 // 1 GB uncompressed; parsing streams, so this only guards runaway inputs
	epgCacheFile       = "epg.json"
)

// Service handles EPG data fetching, parsing, and querying.
type Service struct {
	cfgManager *config.Manager
	storageDir string
	client     *http.Client

	mu                      sync.RWMutex
	schedule                *models.EPGSchedule
	refreshing              bool
	lastExhaustedRefresh    time.Time // last automatic refresh started by RefreshIfExhausted
	lastError               string
	discoveredSourceCount   int
	restoreDone             chan struct{}
	hdHomeRunProfileSources func(config.Settings) []config.LivePlaylistSource
	hdHomeRunMu             sync.Mutex
	hdHomeRunCache          map[string]hdHomeRunGuideCache
	hdHomeRunGuideURL       string         // test endpoint; production always uses SiliconDust
	xmltvInvalidTimes       map[string]int // optional diagnostics on the isolated HDHomeRun importer
	xmltvUserAgent          string         // optional application identity for native guide requests

	// normalizedIDIndex/normalizedNameIndex let findProgramsByChannelMatch resolve most
	// misses with an O(1) lookup instead of the linear scan it used to always fall back to
	// (normalizeChannelID(candidate) == normalizeChannelID(every program key), for every
	// program key, for every miss) - that scan, multiplied by a caller passing many channel
	// IDs at once (sports auto-link, live search), was slow enough to make those endpoints
	// hang outright on a large (tens of thousands of channels) playlist. Built once whenever
	// schedule is (re)assigned, not per lookup. Keys shared by different guide channels are
	// left out, and there is no partial-match fallback beyond these two indexes.
	normalizedIDIndex   map[string]string
	normalizedNameIndex map[string]string
	// exactNameIndex is consulted before the normalized indexes. Normalization strips
	// HD/SD suffixes, so a tuner's "WSIM" and "WSIM-SD" subchannels collide there and
	// are both dropped as ambiguous, while their exact display names stay distinct.
	exactNameIndex map[string]string
}

type epgXMLTVSource struct {
	name     string
	url      string
	proxyURL string
	priority int
	inferred bool
}

type epgXtreamSource struct {
	name     string
	settings config.Settings
}

// NewService creates a new EPG service.
func NewService(storageDir string, cfgManager *config.Manager) *Service {
	initialSchedule := &models.EPGSchedule{
		Channels: make(map[string]models.EPGChannel),
		Programs: make(map[string][]models.EPGProgram),
	}
	s := &Service{
		cfgManager: cfgManager,
		storageDir: storageDir,
		client: apiusage.TrackClient(&http.Client{
			Timeout: defaultHTTPTimeout,
		}, "Live TV", "EPG fetch"),
		schedule:    initialSchedule,
		restoreDone: make(chan struct{}),
	}

	// Ensure cache directory exists
	cacheDir := filepath.Join(storageDir, "epg")
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		log.Printf("[epg] failed to create cache directory: %v", err)
	}

	// A large guide cache can take close to a second to decode. Restore it in
	// the background so backend health does not depend on guide size. Only
	// install the cache if a concurrent refresh has not already replaced the
	// initial empty schedule.
	go func() {
		defer close(s.restoreDone)
		started := time.Now()
		schedule, err := s.readFromDisk()
		if err != nil {
			log.Printf("[epg] no cached EPG data found or error loading: %v", err)
			return
		}

		installed := s.installRestoredSchedule(initialSchedule, schedule)
		releaseGuideMemory()
		if !installed {
			log.Printf("[epg] skipped stale cached EPG data after concurrent refresh")
			return
		}
		now := time.Now().UTC()
		_, upcoming, _, latest, hoursLeft := scheduleCoverage(schedule, now).logFields(now)
		log.Printf("[epg] loaded cached EPG data: %d channels, %d programs in %s lastUpdated=%s channelsUpcoming=%d latestStop=%s hoursLeft=%d",
			len(schedule.Channels), countSchedulePrograms(schedule), time.Since(started),
			schedule.LastUpdated.UTC().Format(time.RFC3339), upcoming, latest, hoursLeft)
	}()

	return s
}

func (s *Service) installRestoredSchedule(initial, restored *models.EPGSchedule) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.schedule != initial {
		return false
	}
	s.schedule = restored
	s.rebuildScheduleIndexLocked()
	return true
}

// rebuildScheduleIndexLocked recomputes normalizedIDIndex/normalizedNameIndex from the
// current s.schedule. Caller must hold s.mu (write lock) - called immediately after every
// s.schedule reassignment so the indexes never go stale relative to the data they cover.
func (s *Service) rebuildScheduleIndexLocked() {
	// Keys shared by different guide channels are dropped (same rule as GetNowPlaying)
	// so a playlist channel never binds to whichever entry map iteration saw last.
	idIndex := make(map[string]string, len(s.schedule.Programs))
	ambiguousIDs := make(map[string]struct{})
	for channelID := range s.schedule.Programs {
		addUnambiguousIndexKey(idIndex, ambiguousIDs, normalizeChannelID(channelID), channelID)
	}
	nameIndex := make(map[string]string, len(s.schedule.Channels))
	ambiguousNames := make(map[string]struct{})
	exactIndex := make(map[string]string, len(s.schedule.Channels))
	ambiguousExact := make(map[string]struct{})
	for channelID, ch := range s.schedule.Channels {
		if _, hasPrograms := s.schedule.Programs[channelID]; !hasPrograms {
			continue
		}
		for _, name := range append([]string{ch.Name}, ch.Aliases...) {
			addUnambiguousIndexKey(nameIndex, ambiguousNames, normalizeChannelID(name), channelID)
			addUnambiguousIndexKey(exactIndex, ambiguousExact, exactChannelName(name), channelID)
		}
	}
	s.normalizedIDIndex = idIndex
	s.normalizedNameIndex = nameIndex
	s.exactNameIndex = exactIndex
}

func exactChannelName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func addUnambiguousIndexKey(index map[string]string, ambiguous map[string]struct{}, key, channelID string) {
	if key == "" {
		return
	}
	if _, isAmbiguous := ambiguous[key]; isAmbiguous {
		return
	}
	if existing, exists := index[key]; exists && existing != channelID {
		delete(index, key)
		ambiguous[key] = struct{}{}
		return
	}
	index[key] = channelID
}

// countPrograms returns total number of programs across all channels.
func (s *Service) countPrograms() int {
	return countSchedulePrograms(s.schedule)
}

func countSchedulePrograms(schedule *models.EPGSchedule) int {
	if schedule == nil {
		return 0
	}
	count := 0
	for _, progs := range schedule.Programs {
		count += len(progs)
	}
	return count
}

func liveSourceEnabled(source config.LivePlaylistSource) bool {
	return source.Enabled == nil || *source.Enabled
}

func configuredLiveSources(settings config.Settings) []config.LivePlaylistSource {
	if len(settings.Live.Sources) > 0 {
		return settings.Live.Sources
	}
	return settings.Live.PlaylistSources
}

func isEPGRefreshEnabled(settings config.Settings) bool {
	if settings.Live.EPG.Enabled {
		return true
	}
	for _, source := range configuredLiveSources(settings) {
		if liveSourceEnabled(source) && source.EPG.Enabled {
			return true
		}
	}
	return false
}

func appendEPGXMLTVSources(result []epgXMLTVSource, epgSettings config.EPGSettings, namePrefix, proxyURL string, priorityOffset int) []epgXMLTVSource {
	if strings.TrimSpace(epgSettings.XmltvUrl) != "" {
		result = append(result, epgXMLTVSource{
			name:     namePrefix,
			url:      strings.TrimSpace(epgSettings.XmltvUrl),
			proxyURL: strings.TrimSpace(proxyURL),
			priority: priorityOffset,
		})
	}

	for _, source := range epgSettings.Sources {
		if !source.Enabled {
			continue
		}
		if strings.TrimSpace(strings.ToLower(source.Type)) != "xmltv" {
			log.Printf("[epg] skipping unknown source type: %s", source.Type)
			continue
		}
		if strings.TrimSpace(source.URL) == "" {
			continue
		}
		name := strings.TrimSpace(source.Name)
		if name == "" {
			name = fmt.Sprintf("%s source", namePrefix)
		} else if strings.TrimSpace(namePrefix) != "" {
			name = namePrefix + ": " + name
		}
		result = append(result, epgXMLTVSource{
			name:     name,
			url:      strings.TrimSpace(source.URL),
			proxyURL: strings.TrimSpace(proxyURL),
			priority: priorityOffset + source.Priority,
		})
	}

	return result
}

func collectXMLTVSources(settings config.Settings) []epgXMLTVSource {
	var result []epgXMLTVSource
	if settings.Live.EPG.Enabled {
		result = appendEPGXMLTVSources(result, settings.Live.EPG, "global EPG", settings.Live.ProxyURL, 0)
	}

	for i, source := range configuredLiveSources(settings) {
		if !liveSourceEnabled(source) || !source.EPG.Enabled {
			continue
		}
		name := strings.TrimSpace(source.Name)
		if name == "" {
			name = fmt.Sprintf("live source %d", i+1)
		}
		proxyURL := source.ProxyURL
		if strings.TrimSpace(proxyURL) == "" {
			proxyURL = settings.Live.ProxyURL
		}
		result = appendEPGXMLTVSources(result, source.EPG, name, proxyURL, 10000+i*1000)
	}

	for i, source := range discoveryPlaylists(settings) {
		if guide := inferPlaylistGuide(source.PlaylistURL); guide != "" {
			result = append(result, epgXMLTVSource{name: fmt.Sprintf("inferred Xtream guide %d", i+1), url: guide, proxyURL: source.ProxyURL, priority: 20000 + i, inferred: true})
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		return result[i].priority < result[j].priority
	})
	return result
}

func countConfiguredXMLTVSources(settings config.Settings) int {
	return len(collectXMLTVSources(settings))
}

func configuredSourceModeCounts(settings config.Settings) (m3uCount, xtreamCount int) {
	for _, source := range configuredLiveSources(settings) {
		if !liveSourceEnabled(source) {
			continue
		}
		mode := strings.TrimSpace(strings.ToLower(source.Mode))
		if mode == "" {
			mode = "m3u"
		}
		switch mode {
		case "xtream":
			xtreamCount++
		default:
			m3uCount++
		}
	}
	return m3uCount, xtreamCount
}

func collectXtreamSources(settings config.Settings) []epgXtreamSource {
	var result []epgXtreamSource
	sources := configuredLiveSources(settings)
	if len(sources) > 0 {
		for i, source := range sources {
			if !liveSourceEnabled(source) || !strings.EqualFold(strings.TrimSpace(source.Mode), "xtream") {
				continue
			}
			if strings.TrimSpace(source.XtreamHost) == "" ||
				strings.TrimSpace(source.XtreamUsername) == "" ||
				strings.TrimSpace(source.XtreamPassword) == "" {
				continue
			}
			if !settings.Live.EPG.Enabled && !source.EPG.Enabled {
				continue
			}
			sourceSettings := settings
			sourceSettings.Live.Mode = "xtream"
			sourceSettings.Live.ProxyURL = strings.TrimSpace(source.ProxyURL)
			if sourceSettings.Live.ProxyURL == "" {
				sourceSettings.Live.ProxyURL = settings.Live.ProxyURL
			}
			sourceSettings.Live.XtreamHost = strings.TrimSpace(source.XtreamHost)
			sourceSettings.Live.XtreamUsername = strings.TrimSpace(source.XtreamUsername)
			sourceSettings.Live.XtreamPassword = strings.TrimSpace(source.XtreamPassword)
			name := strings.TrimSpace(source.Name)
			if name == "" {
				name = fmt.Sprintf("xtream source %d", i+1)
			}
			result = append(result, epgXtreamSource{name: name, settings: sourceSettings})
		}
		return result
	}

	if strings.EqualFold(settings.Live.Mode, "xtream") &&
		strings.TrimSpace(settings.Live.XtreamHost) != "" &&
		strings.TrimSpace(settings.Live.XtreamUsername) != "" &&
		strings.TrimSpace(settings.Live.XtreamPassword) != "" &&
		settings.Live.EPG.Enabled {
		result = append(result, epgXtreamSource{name: "global Xtream", settings: settings})
	}
	return result
}

// GetStatus returns the current EPG service status.
func (s *Service) GetStatus() models.EPGStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	settings, err := s.cfgManager.Load()
	if err != nil {
		return models.EPGStatus{Enabled: false}
	}

	status := models.EPGStatus{
		Enabled:      isEPGRefreshEnabled(settings) || len(s.hdHomeRunSources(settings)) > 0,
		ChannelCount: len(s.schedule.Channels),
		ProgramCount: s.countPrograms(),
		Refreshing:   s.refreshing,
		LastError:    s.lastError,
		SourceCount:  countConfiguredXMLTVSources(settings) + len(s.hdHomeRunSources(settings)) + s.discoveredSourceCount,
	}

	if !s.schedule.LastUpdated.IsZero() {
		status.LastRefresh = &s.schedule.LastUpdated
	}

	return status
}

// parseXMLTVTime parses XMLTV time format (YYYYMMDDHHmmss +/-HHMM).
var xmltvTimeRegex = regexp.MustCompile(`^(\d{12}(?:\d{2})?)(?:\s*([+-]\d{4}))?$`)

// Precompiled for normalizeChannelID, which is called (indirectly, via
// findProgramsByChannelMatch's linear scan) once per EPG channel on every unmatched
// lookup - recompiling these from scratch per call (as this used to do) made a single
// miss against a large EPG dataset cost tens of thousands of regexp.MustCompile calls.
var (
	countryPrefixRegex = regexp.MustCompile(`^[a-z]{2}\s*[\|\-]\s*`)
	countrySuffixRegex = regexp.MustCompile(`\.[a-z]{2}$`)
	nonAlphaNumRegex   = regexp.MustCompile(`[^a-z0-9]`)
)
