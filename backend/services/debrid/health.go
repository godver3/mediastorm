package debrid

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/models"
)

// trackCacheEntry stores cached track probe results
type trackCacheEntry struct {
	audioTracks    []AudioTrackInfo
	subtitleTracks []SubtitleTrackInfo
	probeError     string
	expiresAt      time.Time
}

type preResolvedHealthCacheEntry struct {
	health    DebridHealthCheck
	expiresAt time.Time
}

const preResolvedPositiveHealthTTL = 2 * time.Minute

// HealthService checks debrid item health by verifying cached status.
type HealthService struct {
	cfg         *config.Manager
	ffprobePath string
	fullProber  PreResolvedFullProber
	// Track cache keyed by info hash
	trackCache   map[string]*trackCacheEntry
	trackCacheMu sync.RWMutex
	// Short-lived cache for pre-resolved scraper streams. AIO-style playback URLs
	// can rotate per request and rate-limit when probed repeatedly.
	preResolvedHealthCache   map[string]*preResolvedHealthCacheEntry
	preResolvedHealthCacheMu sync.RWMutex
	// Track which hashes are currently being probed
	probing   map[string]bool
	probingMu sync.Mutex
	// Track torrents currently in use by active playback sessions.
	// Key: "provider:torrentID", value: true.
	// Health checks skip deletion for torrents in this set.
	activeTorrents   map[string]bool
	activeTorrentsMu sync.Mutex
}

// PreResolvedFullProber supplies the same full media probe consumed by prequeue.
type PreResolvedFullProber interface {
	ProbeVideoFull(ctx context.Context, path string) (*models.VideoFullResult, error)
}

// NewHealthService creates a new debrid health check service.
func NewHealthService(cfg *config.Manager) *HealthService {
	return &HealthService{
		cfg:                    cfg,
		trackCache:             make(map[string]*trackCacheEntry),
		preResolvedHealthCache: make(map[string]*preResolvedHealthCacheEntry),
		probing:                make(map[string]bool),
		activeTorrents:         make(map[string]bool),
	}
}

// SetFFProbePath sets the ffprobe path for probing pre-resolved streams.
func (s *HealthService) SetFFProbePath(path string) {
	s.ffprobePath = path
}

// SetFullProber lets pre-resolved health verification produce reusable playback metadata.
func (s *HealthService) SetFullProber(prober PreResolvedFullProber) {
	s.fullProber = prober
}

// MarkTorrentActive registers a torrent as in-use by playback so that
// concurrent health checks will not delete it.
func (s *HealthService) MarkTorrentActive(provider, torrentID string) {
	key := provider + ":" + torrentID
	s.activeTorrentsMu.Lock()
	s.activeTorrents[key] = true
	s.activeTorrentsMu.Unlock()
	log.Printf("[debrid-health] torrent %s marked active for %s", torrentID, provider)
}

// MarkTorrentInactive removes a torrent from the active set, allowing
// future health checks to clean it up normally.
func (s *HealthService) MarkTorrentInactive(provider, torrentID string) {
	key := provider + ":" + torrentID
	s.activeTorrentsMu.Lock()
	delete(s.activeTorrents, key)
	s.activeTorrentsMu.Unlock()
	log.Printf("[debrid-health] torrent %s marked inactive for %s", torrentID, provider)
}

// isTorrentActive checks whether any torrent for the given provider is active
// for playback. Since TorBox reuses torrent IDs for the same hash, we need to
// check by provider name — the health checker's torrentID may differ from the
// playback torrentID even though they reference the same underlying content.
func (s *HealthService) isTorrentActive(provider, torrentID string) bool {
	key := provider + ":" + torrentID
	s.activeTorrentsMu.Lock()
	active := s.activeTorrents[key]
	s.activeTorrentsMu.Unlock()
	return active
}

// deleteHealthCheckTorrent removes temporary health-check state without
// disrupting playback when a provider reuses an existing torrent ID.
func (s *HealthService) deleteHealthCheckTorrent(ctx context.Context, client Provider, provider, torrentID string) {
	if s.isTorrentActive(provider, torrentID) {
		log.Printf("[debrid-health] skipping delete of torrent %s — active playback session on %s", torrentID, provider)
		return
	}
	if err := client.DeleteTorrent(ctx, torrentID); err != nil {
		log.Printf("[debrid-health] warning: failed to delete torrent %s from %s: %v", torrentID, provider, err)
	}
}

func preResolvedHealthCacheKey(result models.NZBResult) string {
	parts := []string{
		strings.ToLower(strings.TrimSpace(result.Attributes["scraper"])),
		strings.ToLower(strings.TrimSpace(result.Attributes["tracker"])),
		strings.ToLower(strings.TrimSpace(result.Attributes["raw_title"])),
		strings.ToLower(strings.TrimSpace(result.Title)),
	}
	for i, part := range parts {
		parts[i] = strings.Join(strings.Fields(part), " ")
	}
	return strings.Join(parts, "|")
}

func cloneDebridHealthCheck(in DebridHealthCheck) DebridHealthCheck {
	out := in
	if in.AudioTracks != nil {
		out.AudioTracks = append([]AudioTrackInfo(nil), in.AudioTracks...)
	}
	if in.SubtitleTracks != nil {
		out.SubtitleTracks = append([]SubtitleTrackInfo(nil), in.SubtitleTracks...)
	}
	out.MediaProbe = cloneVideoFullResult(in.MediaProbe)
	return out
}

func cloneVideoFullResult(in *models.VideoFullResult) *models.VideoFullResult {
	if in == nil {
		return nil
	}
	out := *in
	out.AudioStreams = append([]models.AudioStreamInfo(nil), in.AudioStreams...)
	out.SubtitleStreams = append([]models.SubtitleStreamInfo(nil), in.SubtitleStreams...)
	if in.DolbyVisionConfiguration != nil {
		configuration := *in.DolbyVisionConfiguration
		out.DolbyVisionConfiguration = &configuration
	}
	return &out
}

func (s *HealthService) cachedPreResolvedHealth(key string) (*DebridHealthCheck, bool) {
	if s == nil || key == "" {
		return nil, false
	}
	s.preResolvedHealthCacheMu.RLock()
	entry := s.preResolvedHealthCache[key]
	s.preResolvedHealthCacheMu.RUnlock()
	if entry == nil {
		return nil, false
	}
	if time.Now().After(entry.expiresAt) {
		s.preResolvedHealthCacheMu.Lock()
		if current := s.preResolvedHealthCache[key]; current == entry {
			delete(s.preResolvedHealthCache, key)
		}
		s.preResolvedHealthCacheMu.Unlock()
		return nil, false
	}
	health := cloneDebridHealthCheck(entry.health)
	return &health, true
}

func (s *HealthService) rememberPreResolvedHealth(key string, health *DebridHealthCheck) {
	if s == nil || key == "" || health == nil || !health.Healthy || !health.Cached {
		return
	}
	entry := &preResolvedHealthCacheEntry{
		health:    cloneDebridHealthCheck(*health),
		expiresAt: time.Now().Add(preResolvedPositiveHealthTTL),
	}
	s.preResolvedHealthCacheMu.Lock()
	s.preResolvedHealthCache[key] = entry
	s.preResolvedHealthCacheMu.Unlock()
}

func appendProbeNote(existing, note string) string {
	existing = strings.TrimSpace(existing)
	note = strings.TrimSpace(note)
	if existing == "" {
		return note
	}
	if note == "" {
		return existing
	}
	return existing + "; " + note
}

// DebridHealthCheck represents the health status of a debrid item.
type DebridHealthCheck struct {
	Healthy      bool   `json:"healthy"`
	Status       string `json:"status"`
	Cached       bool   `json:"cached"`
	Provider     string `json:"provider"`
	InfoHash     string `json:"infoHash,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	// Track info (populated when cached)
	AudioTracks     []AudioTrackInfo        `json:"audioTracks,omitempty"`
	SubtitleTracks  []SubtitleTrackInfo     `json:"subtitleTracks,omitempty"`
	TrackProbeError string                  `json:"trackProbeError,omitempty"`
	TracksLoading   bool                    `json:"tracksLoading,omitempty"`
	MediaProbe      *models.VideoFullResult `json:"-"`
}

// AudioTrackInfo contains metadata for an audio track.
type AudioTrackInfo struct {
	Index    int    `json:"index"`
	Language string `json:"language"`
	Codec    string `json:"codec"`
	Profile  string `json:"profile,omitempty"`
	Title    string `json:"title,omitempty"`
}

// SubtitleTrackInfo contains metadata for a subtitle track.
type SubtitleTrackInfo struct {
	Index      int    `json:"index"`
	Language   string `json:"language"`
	Codec      string `json:"codec"`
	Title      string `json:"title,omitempty"`
	Forced     bool   `json:"forced"`
	IsBitmap   bool   `json:"isBitmap"`
	BitmapType string `json:"bitmapType,omitempty"`
}

// CheckHealth verifies if a debrid result is healthy (cached and available).
// For Real-Debrid, this checks instant availability.
// For uncached items, we optionally add+check+remove to verify.
func (s *HealthService) CheckHealth(ctx context.Context, result models.NZBResult, verifyUncached bool) (*DebridHealthCheck, error) {
	return s.checkHealth(ctx, result, verifyUncached, false)
}

// CheckQuickCacheOnly checks cache state only when it can be done without adding
// or removing torrents. It returns status=skipped when no safe quick path exists.
func (s *HealthService) CheckQuickCacheOnly(ctx context.Context, result models.NZBResult) (*DebridHealthCheck, error) {
	return s.checkHealth(ctx, result, false, true)
}

// CheckQuickCacheOnlyBulk checks cache state for multiple results without adding
// or removing torrents. Duplicate info hashes are checked once.
func (s *HealthService) CheckQuickCacheOnlyBulk(ctx context.Context, results []models.NZBResult) ([]*DebridHealthCheck, error) {
	out := make([]*DebridHealthCheck, len(results))
	if len(results) == 0 {
		return out, nil
	}
	if s.cfg == nil {
		return nil, fmt.Errorf("health service not configured")
	}

	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	if out, ok := s.checkQuickCacheAcrossProvidersBulk(ctx, settings, results); ok {
		return out, nil
	}

	type workItem struct {
		index int
		key   string
	}

	byKey := make(map[string][]int)
	var ordered []workItem
	for i, result := range results {
		key := quickCacheDedupKey(result)
		if key == "" {
			ordered = append(ordered, workItem{index: i})
			continue
		}
		if _, ok := byKey[key]; !ok {
			ordered = append(ordered, workItem{index: i, key: key})
		}
		byKey[key] = append(byKey[key], i)
	}

	var mu sync.Mutex
	queue := make(chan workItem)
	workerCount := 4
	if len(ordered) < workerCount {
		workerCount = len(ordered)
	}
	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range queue {
				health, err := s.CheckQuickCacheOnly(ctx, results[item.index])
				if err != nil {
					health = &DebridHealthCheck{
						Healthy:      false,
						Status:       "error",
						Cached:       false,
						ErrorMessage: err.Error(),
					}
				}
				mu.Lock()
				if item.key != "" {
					for _, idx := range byKey[item.key] {
						copied := cloneDebridHealthCheck(*health)
						out[idx] = &copied
					}
				} else {
					out[item.index] = health
				}
				mu.Unlock()
			}
		}()
	}

	for _, item := range ordered {
		select {
		case <-ctx.Done():
			close(queue)
			wg.Wait()
			return out, ctx.Err()
		case queue <- item:
		}
	}
	close(queue)
	wg.Wait()

	for i := range out {
		if out[i] == nil {
			out[i] = &DebridHealthCheck{
				Healthy:      false,
				Status:       "skipped",
				Cached:       false,
				ErrorMessage: "quick cache check did not run",
			}
		}
	}
	return out, nil
}
