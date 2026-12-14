package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
	"novastream/services/streaming"
)

// probeSubtitleStreams lists subtitle streams and preserves their ordering for FFmpeg mapping
func (m *HLSManager) probeSubtitleStreams(ctx context.Context, path string) (streams []subtitleStreamInfo, err error) {
	if m.ffprobePath == "" {
		return nil, fmt.Errorf("ffprobe not configured")
	}

	// For external URLs, probe directly instead of going through provider
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return m.probeSubtitleStreamsFromURL(ctx, path)
	}

	if m.streamer == nil {
		return nil, fmt.Errorf("streamer not configured")
	}

	// Try to get a direct URL for probing (needed for files with moov atom at end)
	// This allows ffprobe to seek instead of relying on the first 16MB containing metadata
	if directProvider, ok := m.streamer.(streaming.DirectURLProvider); ok {
		if directURL, err := directProvider.GetDirectURL(ctx, path); err == nil && directURL != "" {
			log.Printf("[hls] probing subtitles using direct URL for path: %s", path)
			return m.probeSubtitleStreamsFromURL(ctx, directURL)
		} else if err != nil {
			log.Printf("[hls] failed to get direct URL for subtitle probe: %v", err)
		}
	}

	// Try local WebDAV URL as fallback (for usenet content)
	if webdavURL, ok := m.buildLocalWebDAVURLFromPath(path); ok {
		log.Printf("[hls] probing subtitles using local WebDAV URL for path: %s", path)
		return m.probeSubtitleStreamsFromURL(ctx, webdavURL)
	}

	// Fall back to pipe-based probe with first 16MB
	log.Printf("[hls] probing subtitles using pipe method for path: %s", path)
	request := streaming.Request{
		Path:        path,
		Method:      http.MethodGet,
		RangeHeader: "bytes=0-16777215",
	}

	resp, err := m.streamer.Stream(ctx, request)
	if err != nil {
		log.Printf("[hls] failed to probe subtitle streams: %v", err)
		return nil, err
	}
	if resp.Body == nil {
		resp.Close()
		return nil, fmt.Errorf("subtitle probe returned empty body")
	}
	defer resp.Close()

	pr, pw := io.Pipe()
	copyDone := make(chan error, 1)

	go func() {
		defer pw.Close()
		buf := make([]byte, 128*1024)
		_, copyErr := io.CopyBuffer(pw, resp.Body, buf)
		copyDone <- copyErr
	}()

	probeCtx, probeCancel := context.WithTimeout(ctx, 15*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-select_streams", "s",
		"-show_entries", "stream=index,codec_name",
		"-of", "json",
		"-i", "pipe:0",
	}

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	cmd.Stdin = pr

	output, err := cmd.Output()
	if err != nil {
		pw.CloseWithError(err)
		log.Printf("[hls] ffprobe subtitle failed: %v", err)
		return nil, err
	}

	var result struct {
		Streams []struct {
			Index     int    `json:"index"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		log.Printf("[hls] failed to parse ffprobe subtitle output: %v", err)
		return nil, err
	}

	// Text-based subtitle codecs that can be converted to WebVTT
	textSubtitleCodecs := map[string]bool{
		"subrip": true, "srt": true, "ass": true, "ssa": true,
		"webvtt": true, "vtt": true, "mov_text": true, "text": true,
		"ttml": true, "sami": true, "microdvd": true, "jacosub": true,
		"mpl2": true, "pjs": true, "realtext": true, "stl": true,
		"subviewer": true, "subviewer1": true, "vplayer": true,
	}
	// Bitmap subtitle codecs (cannot extract to VTT, but native player can render)
	bitmapSubtitleCodecs := map[string]bool{
		"hdmv_pgs_subtitle": true, "pgssub": true, "pgs": true,
		"dvd_subtitle": true, "dvdsub": true,
		"dvb_subtitle": true, "dvbsub": true,
		"xsub": true,
	}

	streams = make([]subtitleStreamInfo, 0, len(result.Streams))
	for _, stream := range result.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		isBitmap := bitmapSubtitleCodecs[codec]
		// Skip completely unknown subtitle formats
		if !textSubtitleCodecs[codec] && !isBitmap {
			continue
		}
		streams = append(streams, subtitleStreamInfo{Index: stream.Index, Codec: codec, IsBitmap: isBitmap})
	}

	log.Printf("[hls] subtitle probe results: streams=%d", len(streams))
	return streams, nil
}

// probeSubtitleStreamsFromURL probes subtitle streams directly from an external URL
func (m *HLSManager) probeSubtitleStreamsFromURL(ctx context.Context, url string) (streams []subtitleStreamInfo, err error) {
	log.Printf("[hls] probing subtitle streams from external URL: %s", requestsecurity.URLForLog(url))

	// Use 60 second timeout for external URLs (need to download data over network)
	probeCtx, probeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-select_streams", "s",
		"-show_entries", "stream=index,codec_name",
		"-of", "json",
		"-i", url,
	}
	args = append(m.externalFFmpegHeaders(url), args...)

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	output, err := cmd.Output()
	if err != nil {
		log.Printf("[hls] ffprobe subtitle from URL failed: %v", err)
		return nil, err
	}

	var result struct {
		Streams []struct {
			Index     int    `json:"index"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		log.Printf("[hls] failed to parse ffprobe subtitle output from URL: %v", err)
		return nil, err
	}

	// Text-based subtitle codecs that can be converted to WebVTT
	textSubtitleCodecs := map[string]bool{
		"subrip": true, "srt": true, "ass": true, "ssa": true,
		"webvtt": true, "vtt": true, "mov_text": true, "text": true,
		"ttml": true, "sami": true, "microdvd": true, "jacosub": true,
		"mpl2": true, "pjs": true, "realtext": true, "stl": true,
		"subviewer": true, "subviewer1": true, "vplayer": true,
	}
	// Bitmap subtitle codecs (cannot extract to VTT, but native player can render)
	bitmapSubtitleCodecs := map[string]bool{
		"hdmv_pgs_subtitle": true, "pgssub": true, "pgs": true,
		"dvd_subtitle": true, "dvdsub": true,
		"dvb_subtitle": true, "dvbsub": true,
		"xsub": true,
	}

	streams = make([]subtitleStreamInfo, 0, len(result.Streams))
	for _, stream := range result.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		isBitmap := bitmapSubtitleCodecs[codec]
		// Skip completely unknown subtitle formats
		if !textSubtitleCodecs[codec] && !isBitmap {
			continue
		}
		streams = append(streams, subtitleStreamInfo{Index: stream.Index, Codec: codec, IsBitmap: isBitmap})
	}

	log.Printf("[hls] subtitle probe from URL results: streams=%d", len(streams))
	return streams, nil
}

// probeDuration attempts to get the file duration using ffprobe
func (m *HLSManager) probeDuration(ctx context.Context, cleanPath string) (float64, error) {
	if m.ffprobePath == "" {
		return 0, fmt.Errorf("ffprobe not configured")
	}

	// For external URLs, probe directly
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		return m.probeDurationFromURL(ctx, cleanPath)
	}

	if m.streamer == nil {
		return 0, fmt.Errorf("stream provider not configured")
	}

	// Request first 16MB to probe
	request := streaming.Request{
		Path:        cleanPath,
		Method:      http.MethodGet,
		RangeHeader: "bytes=0-16777215", // 16MB
	}

	resp, err := m.streamer.Stream(ctx, request)
	if err != nil {
		return 0, fmt.Errorf("provider stream: %w", err)
	}
	if resp.Body == nil {
		resp.Close()
		return 0, fmt.Errorf("provider stream returned empty body")
	}
	defer resp.Close()

	// Create pipe to feed data to ffprobe
	pr, pw := io.Pipe()
	copyDone := make(chan error, 1)

	go func() {
		defer pw.Close()
		buf := make([]byte, 128*1024)
		_, copyErr := io.CopyBuffer(pw, resp.Body, buf)
		copyDone <- copyErr
	}()

	// Run ffprobe with timeout
	probeCtx, probeCancel := context.WithTimeout(ctx, 15*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		"-i", "pipe:0",
	}

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	cmd.Stdin = pr

	output, err := cmd.Output()
	if err != nil {
		pw.CloseWithError(err)
		return 0, fmt.Errorf("ffprobe execution: %w", err)
	}

	// Parse duration from output
	durationStr := strings.TrimSpace(string(output))
	duration, err := strconv.ParseFloat(durationStr, 64)
	if err != nil {
		return 0, fmt.Errorf("parse duration %q: %w", durationStr, err)
	}

	return duration, nil
}

// probeDurationFromURL probes duration directly from an external URL
func (m *HLSManager) probeDurationFromURL(ctx context.Context, url string) (float64, error) {
	log.Printf("[hls] probing duration from external URL: %s", url)

	// Use 60 second timeout for external URLs (need to download data over network)
	probeCtx, probeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		"-i", url,
	}
	args = append(m.externalFFmpegHeaders(url), args...)

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	output, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe execution: %w", err)
	}

	durationStr := strings.TrimSpace(string(output))
	duration, err := strconv.ParseFloat(durationStr, 64)
	if err != nil {
		return 0, fmt.Errorf("parse duration %q: %w", durationStr, err)
	}

	log.Printf("[hls] probed duration from URL: %.2f seconds", duration)
	return duration, nil
}

// probeKeyframePosition finds the actual keyframe position FFmpeg will seek to for a given time.
// When FFmpeg uses input seeking (-ss before -i), it seeks to the nearest keyframe at or before
// the requested time. This function determines that actual keyframe position so we can extract
// subtitles from the same position for proper sync.
// Returns the keyframe PTS in seconds, or the original seekTime if probing fails.
func (m *HLSManager) probeKeyframePosition(ctx context.Context, path string, seekTime float64) float64 {
	if m.ffprobePath == "" || seekTime <= 0 {
		return seekTime
	}

	// For external URLs, probe directly
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return m.probeKeyframePositionFromURL(ctx, path, seekTime)
	}

	// Try to get a direct URL for probing
	if m.streamer != nil {
		if directProvider, ok := m.streamer.(streaming.DirectURLProvider); ok {
			if directURL, err := directProvider.GetDirectURL(ctx, path); err == nil && directURL != "" {
				log.Printf("[hls] probing keyframe position using direct URL for path: %s seekTime: %.3f", path, seekTime)
				return m.probeKeyframePositionFromURL(ctx, directURL, seekTime)
			}
		}
	}

	// Try local WebDAV URL as fallback
	if webdavURL, ok := m.buildLocalWebDAVURLFromPath(path); ok {
		log.Printf("[hls] probing keyframe position using local WebDAV URL for path: %s seekTime: %.3f", path, seekTime)
		return m.probeKeyframePositionFromURL(ctx, webdavURL, seekTime)
	}

	log.Printf("[hls] no direct URL available for keyframe probe, using requested time: %.3f", seekTime)
	return seekTime
}

// probeKeyframePositionFromURL probes the actual keyframe position from a URL.
// Uses ffprobe to find the nearest keyframe at or after the requested time.
// This tells us where FFmpeg will actually start when using input seeking.
func (m *HLSManager) probeKeyframePositionFromURL(ctx context.Context, url string, seekTime float64) float64 {
	log.Printf("[hls] probing keyframe position from URL at %.3fs", seekTime)

	probeCtx, probeCancel := context.WithTimeout(ctx, 30*time.Second)
	defer probeCancel()

	// Use ffprobe with -read_intervals to start reading from seekTime
	// -skip_frame nokey skips non-keyframes so we only see keyframes
	// -show_frames is required for frame-level queries
	// Format: -read_intervals START%+#COUNT means "read COUNT frames starting from START seconds"
	args := []string{
		"-v", "error",
		"-probesize", "1000000", // 1MB (faster startup)
		"-analyzeduration", "500000", // 0.5s (faster startup)
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-i", url,
		"-select_streams", "v:0",
		"-skip_frame", "nokey",
		"-show_frames",
		"-show_entries", "frame=pts_time",
		"-read_intervals", fmt.Sprintf("%.3f%%+#1", seekTime),
		"-of", "csv=p=0",
	}
	args = append(m.externalFFmpegHeaders(url), args...)

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	output, err := cmd.Output()
	if err != nil {
		// Try alternative approach without -skip_frame (some formats like HEVC may not support it well)
		log.Printf("[hls] keyframe probe with skip_frame failed: %v, trying without skip_frame", err)
		args = []string{
			"-v", "error",
			"-probesize", "1000000", // 1MB (faster startup)
			"-analyzeduration", "500000", // 0.5s (faster startup)
			"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
			"-i", url,
			"-select_streams", "v:0",
			"-show_frames",
			"-show_entries", "frame=pts_time,key_frame",
			"-read_intervals", fmt.Sprintf("%.3f%%+#5", seekTime),
			"-of", "csv=p=0",
		}
		args = append(m.externalFFmpegHeaders(url), args...)
		cmd = exec.CommandContext(probeCtx, m.ffprobePath, args...)
		output, err = cmd.Output()
		if err != nil {
			log.Printf("[hls] keyframe probe failed: %v, using requested time: %.3f", err, seekTime)
			return seekTime
		}

		// Parse output to find first keyframe (key_frame=1)
		lines := strings.Split(strings.TrimSpace(string(output)), "\n")
		for _, line := range lines {
			parts := strings.Split(line, ",")
			if len(parts) >= 2 && strings.TrimSpace(parts[1]) == "1" {
				if pts, parseErr := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64); parseErr == nil {
					delta := pts - seekTime
					log.Printf("[hls] keyframe probe (fallback): requested=%.3fs actual=%.3fs delta=%.3fs", seekTime, pts, delta)
					return pts
				}
			}
		}
		log.Printf("[hls] keyframe probe fallback found no keyframes, using requested time: %.3f", seekTime)
		return seekTime
	}

	ptsStr := strings.TrimSpace(string(output))
	if ptsStr == "" {
		log.Printf("[hls] keyframe probe returned empty PTS, using requested time: %.3f", seekTime)
		return seekTime
	}

	// Handle output format: might include HDR metadata after the PTS
	// e.g., "765.123" or "765.123,Mastering display metadata,..."
	parts := strings.Split(ptsStr, ",")
	ptsStr = strings.TrimSpace(parts[0])

	keyframePTS, err := strconv.ParseFloat(ptsStr, 64)
	if err != nil {
		log.Printf("[hls] failed to parse keyframe PTS %q: %v, using requested time: %.3f", ptsStr, err, seekTime)
		return seekTime
	}

	delta := keyframePTS - seekTime
	log.Printf("[hls] keyframe probe: requested=%.3fs actual=%.3fs delta=%.3fs", seekTime, keyframePTS, delta)

	return keyframePTS
}

// videoMapSpec returns the -map specifier of the primary video stream.
func (p *UnifiedProbeResult) videoMapSpec() string {
	if p != nil && p.VideoMap != "" {
		return p.VideoMap
	}
	return "0:v:0"
}
