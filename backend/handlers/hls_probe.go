package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/internal/streamheaders"
	"novastream/models"
	"novastream/services/streaming"
)

// audioStreamInfo holds metadata for an audio stream
type audioStreamInfo struct {
	Index    int
	Codec    string
	Profile  string
	Language string
	Title    string
	Channels int // 0 when unknown
}

// subtitleStreamInfo holds metadata for a subtitle stream
type subtitleStreamInfo struct {
	Index     int
	Codec     string
	Language  string
	Title     string
	IsForced  bool
	IsDefault bool
	IsBitmap  bool // True for PGS, HDMV, DVD subtitles (can't extract to VTT, but native player can render)
	// Map is the -map specifier (by PID in MPEG-TS, "" for the index); Width
	// and Height are a picture subtitle's canvas, 0 when the file does not say.
	Map           string
	Width, Height int
}

// isHLSCommentaryTrack checks if an audio track is a commentary track based on its title
func isHLSCommentaryTrack(title string) bool {
	lowerTitle := strings.ToLower(strings.TrimSpace(title))
	commentaryIndicators := []string{
		"commentary",
		"director's commentary",
		"directors commentary",
		"audio commentary",
		"cast commentary",
		"crew commentary",
		"isolated score",
		"music only",
		"score only",
	}
	for _, indicator := range commentaryIndicators {
		if strings.Contains(lowerTitle, indicator) {
			return true
		}
	}
	return false
}

// UnifiedProbeResult holds all data extracted from a single ffprobe call
type UnifiedProbeResult struct {
	Duration      float64
	StartTime     float64
	ColorTransfer string // e.g., "smpte2084" for HDR, "bt709" for SDR
	VideoCodec    string // e.g., "h264", "hevc", "mpeg4" - used to detect incompatible codecs
	VideoPixFmt   string // e.g., "yuv420p", "yuv420p10le" - used for browser copy compatibility
	VideoProfile  string // e.g., "High", "High 10" - used for browser copy compatibility
	VideoWidth    int    // Primary video stream width in pixels
	VideoHeight   int    // Primary video stream height in pixels
	VideoLevel    int    // H.264 level as reported by ffprobe (for example, 41)
	AvgFrameRate  string // e.g., "24000/1001" from primary video stream
	// VideoParamSetsMissing is set for HEVC whose decoder configuration
	// (hvcC) carries no VPS/SPS/PPS: they are only in the stream, and an
	// fMP4 copy has to rebuild the hvcC from them.
	VideoParamSetsMissing bool
	// VideoMap is the FFmpeg -map specifier of the primary video stream when
	// it is not the first one ("" means 0:v:0); see parseUnifiedProbeOutput.
	VideoMap string
	// VideoStreamPID is the MPEG-TS PID of the primary video stream, -1 or 0
	// when unknown or not a transport stream.
	VideoStreamPID int
	// MPEGTS reports that ffprobe found a transport stream (whatever the
	// file is called).
	MPEGTS             bool
	AudioStreams       []audioStreamInfo
	SubtitleStreams    []subtitleStreamInfo
	HasTrueHD          bool
	HasCompatibleAudio bool
	// Extended fields for VideoFullResult compatibility
	HasDolbyVision           bool
	HasHDR10                 bool
	HasHLG                   bool
	DolbyVisionProfile       string
	DolbyVisionConfiguration *models.DolbyVisionConfiguration
}

// cachedProbeEntry stores a probe result with expiration time
type cachedProbeEntry struct {
	result    *UnifiedProbeResult
	expiresAt time.Time
}

const (
	// TTL for cached probe results (shared between prequeue and HLS)
	// Increased to 2 hours to avoid re-probing during audio/subtitle track switches
	probeCacheTTL = 2 * time.Hour
)

// GetCachedProbe retrieves a cached probe result if available and not expired
func (m *HLSManager) GetCachedProbe(path string) *UnifiedProbeResult {
	m.probeCacheMu.RLock()
	defer m.probeCacheMu.RUnlock()

	entry, exists := m.probeCache[path]
	if !exists {
		return nil
	}

	if time.Now().After(entry.expiresAt) {
		return nil // expired
	}

	log.Printf("[hls] probe cache HIT for path: %s", path)
	return entry.result
}

// CacheProbe stores a probe result in the cache with TTL
func (m *HLSManager) CacheProbe(path string, result *UnifiedProbeResult) {
	m.probeCacheMu.Lock()
	defer m.probeCacheMu.Unlock()

	m.probeCache[path] = &cachedProbeEntry{
		result:    result,
		expiresAt: time.Now().Add(probeCacheTTL),
	}
	log.Printf("[hls] probe cached for path: %s (expires in %v)", requestsecurity.URLForLog(path), probeCacheTTL)
}

// cleanupProbeCache removes expired entries from the probe cache
func (m *HLSManager) cleanupProbeCache() {
	m.probeCacheMu.Lock()
	defer m.probeCacheMu.Unlock()

	now := time.Now()
	for path, entry := range m.probeCache {
		if now.After(entry.expiresAt) {
			delete(m.probeCache, path)
		}
	}
}

// probeAllMetadata consolidates what was previously 4 separate ffprobe calls (duration, color, audio, subtitles).
// Results are cached for probeCacheTTL (2h) to avoid redundant probes between prequeue and HLS.
func (m *HLSManager) probeAllMetadata(ctx context.Context, path string) (*UnifiedProbeResult, error) {
	if m.ffprobePath == "" {
		return nil, fmt.Errorf("ffprobe not configured")
	}

	// Check cache first
	if cached := m.GetCachedProbe(path); cached != nil {
		return cached, nil
	}

	isExternalURL := strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://")

	var result *UnifiedProbeResult
	var err error

	// For external URLs, probe directly
	if isExternalURL {
		result, err = m.probeAllMetadataFromURL(ctx, path)
		if err == nil && result != nil {
			m.CacheProbe(path, result)
		}
		return result, err
	}

	// For provider-backed paths, try direct URL first for better metadata access
	if m.streamer != nil {
		if directProvider, ok := m.streamer.(streaming.DirectURLProvider); ok {
			directURL, directErr := directProvider.GetDirectURL(ctx, path)
			if directErr != nil && errors.Is(directErr, streaming.ErrStaleTorrent) {
				return nil, directErr // Propagate stale torrent error immediately
			}
			if directErr == nil && directURL != "" {
				log.Printf("[hls] probing all metadata using direct URL for path: %s", path)
				result, err = m.probeAllMetadataFromURL(ctx, directURL)
				if err == nil && result != nil {
					m.CacheProbe(path, result) // Cache by original path, not direct URL
				}
				return result, err
			}
		}
	}

	// Try local WebDAV URL as fallback (for usenet content)
	if webdavURL, ok := m.buildLocalWebDAVURLFromPath(path); ok {
		log.Printf("[hls] probing all metadata using local WebDAV URL for path: %s", path)
		result, err = m.probeAllMetadataFromURL(ctx, webdavURL)
		if err == nil && result != nil {
			m.CacheProbe(path, result)
		}
		return result, err
	}

	// Fall back to pipe-based probe
	if m.streamer == nil {
		return nil, fmt.Errorf("stream provider not configured")
	}

	log.Printf("[hls] probing all metadata using pipe for path: %s", path)
	request := streaming.Request{
		Path:        path,
		Method:      http.MethodGet,
		RangeHeader: "bytes=0-16777215", // 16MB
	}

	resp, err := m.streamer.Stream(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("provider stream: %w", err)
	}
	if resp.Body == nil {
		resp.Close()
		return nil, fmt.Errorf("provider stream returned empty body")
	}
	defer resp.Close()

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		buf := make([]byte, 128*1024)
		io.CopyBuffer(pw, resp.Body, buf)
	}()

	probeCtx, probeCancel := context.WithTimeout(ctx, 30*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-probesize", "1000000", // 1MB (faster startup)
		"-analyzeduration", "500000", // 0.5s (faster startup)
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-i", "pipe:0",
	}

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	cmd.Stdin = pr
	output, err := cmd.Output()
	if err != nil {
		pw.CloseWithError(err)
		return nil, fmt.Errorf("ffprobe execution: %w", err)
	}

	result, parseErr := m.parseUnifiedProbeOutput(output)
	if parseErr == nil && result != nil {
		m.CacheProbe(path, result)
	}
	return result, parseErr
}

// probeAllMetadataFromURL probes all metadata directly from an external URL
func (m *HLSManager) probeAllMetadataFromURL(ctx context.Context, url string) (*UnifiedProbeResult, error) {
	log.Printf("[hls] probing all metadata from external URL (unified probe)")
	probeURL, _ := streamheaders.Extract(url)

	probeCtx, probeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-probesize", "1000000", // 1MB (faster startup)
		"-analyzeduration", "500000", // 0.5s (faster startup)
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-i", probeURL,
	}
	args = append(m.externalFFmpegHeaders(url), args...)

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe execution: %w", err)
	}

	return m.parseUnifiedProbeOutput(output)
}
