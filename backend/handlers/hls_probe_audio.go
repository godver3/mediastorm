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

// parseUnifiedProbeOutput parses the JSON output from ffprobe -show_format -show_streams
func (m *HLSManager) parseUnifiedProbeOutput(output []byte) (*UnifiedProbeResult, error) {
	var probeData struct {
		Format struct {
			Duration   string `json:"duration"`
			StartTime  string `json:"start_time"`
			FormatName string `json:"format_name"`
		} `json:"format"`
		Streams []struct {
			Index         int               `json:"index"`
			ID            string            `json:"id"`
			CodecType     string            `json:"codec_type"`
			CodecName     string            `json:"codec_name"`
			PixFmt        string            `json:"pix_fmt"`
			Profile       string            `json:"profile"`
			Channels      int               `json:"channels"`
			Width         int               `json:"width"`
			Height        int               `json:"height"`
			Level         int               `json:"level"`
			AvgFrameRate  string            `json:"avg_frame_rate"`
			ExtradataSize *int              `json:"extradata_size"`
			ColorTransfer string            `json:"color_transfer"`
			Tags          map[string]string `json:"tags"`
			Disposition   map[string]int    `json:"disposition"`
		} `json:"streams"`
	}

	if err := json.Unmarshal(output, &probeData); err != nil {
		return nil, fmt.Errorf("parse ffprobe output: %w", err)
	}

	result := &UnifiedProbeResult{}

	// Parse duration
	if probeData.Format.Duration != "" {
		if d, err := strconv.ParseFloat(probeData.Format.Duration, 64); err == nil {
			result.Duration = d
		}
	}
	if probeData.Format.StartTime != "" {
		if s, err := strconv.ParseFloat(probeData.Format.StartTime, 64); err == nil && s > 0 {
			result.StartTime = s
		}
	}

	// Compatible audio codecs for iOS/tvOS HLS
	compatibleCodecs := map[string]bool{
		"aac":  true,
		"ac3":  true,
		"eac3": true,
		"mp3":  true,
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

	// The primary video stream is the first one, except that a source carrying
	// several renditions of one picture (IPTV recordings keep every variant of
	// an adaptive stream: 360p, 1080p, 720p, ...) plays its largest. Cover art
	// is never picked. Only transport streams are searched for the largest:
	// a second video track in Matroska or MP4 is an angle or a preview, and
	// their keyframe indexes are read for the first track.
	result.MPEGTS = strings.Contains(probeData.Format.FormatName, "mpegts")
	primaryVideo, firstVideo := -1, -1
	for i, stream := range probeData.Streams {
		if stream.CodecType != "video" || stream.Disposition["attached_pic"] > 0 {
			continue
		}
		if firstVideo < 0 {
			firstVideo, primaryVideo = i, i
			continue
		}
		if !result.MPEGTS {
			break
		}
		best := probeData.Streams[primaryVideo]
		if stream.Width*stream.Height > best.Width*best.Height {
			primaryVideo = i
		}
	}
	if primaryVideo >= 0 {
		stream := probeData.Streams[primaryVideo]
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		result.VideoCodec = codec
		result.VideoPixFmt = strings.ToLower(strings.TrimSpace(stream.PixFmt))
		result.VideoProfile = strings.ToLower(strings.TrimSpace(stream.Profile))
		result.VideoWidth = stream.Width
		result.VideoHeight = stream.Height
		result.VideoLevel = stream.Level
		result.AvgFrameRate = strings.TrimSpace(stream.AvgFrameRate)
		// An hvcC without parameter set arrays is exactly its 23-byte header.
		result.VideoParamSetsMissing = hevcParamSetsMissing(codec, stream.ExtradataSize)
		result.ColorTransfer = stream.ColorTransfer
		result.VideoStreamPID = -1
		if pid, err := strconv.ParseInt(strings.TrimSpace(stream.ID), 0, 32); err == nil && pid > 0 && result.MPEGTS {
			result.VideoStreamPID = int(pid) // MP4 reports track IDs here too
		}
		if primaryVideo != firstVideo {
			if result.VideoStreamPID > 0 {
				// MPEG-TS: address the stream by PID, which does not depend on
				// how many streams FFmpeg's shorter input probe has found.
				result.VideoMap = fmt.Sprintf("0:i:%d", result.VideoStreamPID)
			} else {
				result.VideoMap = fmt.Sprintf("0:%d", stream.Index)
			}
		}
	}
	if result.ColorTransfer == "" {
		for _, stream := range probeData.Streams {
			if stream.CodecType == "video" && stream.ColorTransfer != "" {
				result.ColorTransfer = stream.ColorTransfer
				break
			}
		}
	}

	for _, stream := range probeData.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))

		switch stream.CodecType {
		case "audio":
			lang := ""
			title := ""
			if stream.Tags != nil {
				lang = stream.Tags["language"]
				title = stream.Tags["title"]
			}
			result.AudioStreams = append(result.AudioStreams, audioStreamInfo{
				Index:    stream.Index,
				Codec:    codec,
				Profile:  strings.TrimSpace(stream.Profile),
				Language: lang,
				Title:    title,
				Channels: stream.Channels,
			})
			if IsIncompatibleAudioCodec(codec) {
				result.HasTrueHD = true
			}
			if compatibleCodecs[codec] {
				result.HasCompatibleAudio = true
			}
		case "subtitle":
			isBitmap := bitmapSubtitleCodecs[codec]
			// Skip completely unknown subtitle formats
			if !textSubtitleCodecs[codec] && !isBitmap {
				continue
			}
			lang := ""
			title := ""
			isForced := false
			isDefault := false
			if stream.Tags != nil {
				lang = stream.Tags["language"]
				title = stream.Tags["title"]
			}
			if stream.Disposition != nil {
				isForced = stream.Disposition["forced"] > 0
				isDefault = stream.Disposition["default"] > 0
			}
			result.SubtitleStreams = append(result.SubtitleStreams, subtitleStreamInfo{
				Index:     stream.Index,
				Codec:     codec,
				Language:  lang,
				Title:     title,
				IsForced:  isForced,
				IsDefault: isDefault,
				IsBitmap:  isBitmap,
				Width:     stream.Width,
				Height:    stream.Height,
			})
			if pid, err := strconv.ParseInt(strings.TrimSpace(stream.ID), 0, 32); err == nil && pid > 0 && result.MPEGTS {
				result.SubtitleStreams[len(result.SubtitleStreams)-1].Map = fmt.Sprintf("0:i:%d", pid)
			}
		}
	}

	log.Printf("[hls] unified probe: duration=%.2f videoCodec=%s colorTransfer=%s audio=%d subtitle=%d hasTrueHD=%v hasCompatible=%v",
		result.Duration, result.VideoCodec, result.ColorTransfer, len(result.AudioStreams), len(result.SubtitleStreams),
		result.HasTrueHD, result.HasCompatibleAudio)

	return result, nil
}

// probeAudioStreams inspects audio streams for codec compatibility and exposes their ordering
func (m *HLSManager) probeAudioStreams(ctx context.Context, path string) (streams []audioStreamInfo, hasTrueHD bool, hasCompatibleAudio bool, err error) {
	if m.ffprobePath == "" {
		return nil, false, true, nil // Assume compatible if we can't probe
	}

	// For external URLs, probe directly instead of going through provider
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return m.probeAudioStreamsFromURL(ctx, path)
	}

	if m.streamer == nil {
		return nil, false, true, nil // Assume compatible if no provider
	}

	// Try to get a direct URL for probing (needed for files with moov atom at end)
	// This allows ffprobe to seek instead of relying on the first 16MB containing metadata
	if directProvider, ok := m.streamer.(streaming.DirectURLProvider); ok {
		if directURL, err := directProvider.GetDirectURL(ctx, path); err == nil && directURL != "" {
			log.Printf("[hls] probing audio using direct URL for path: %s", path)
			return m.probeAudioStreamsFromURL(ctx, directURL)
		} else if err != nil {
			log.Printf("[hls] failed to get direct URL for audio probe: %v", err)
		}
	}

	// Try local WebDAV URL as fallback (for usenet content)
	if webdavURL, ok := m.buildLocalWebDAVURLFromPath(path); ok {
		log.Printf("[hls] probing audio using local WebDAV URL for path: %s", path)
		return m.probeAudioStreamsFromURL(ctx, webdavURL)
	}

	// Fall back to pipe-based probe with first 16MB
	log.Printf("[hls] probing audio using pipe method for path: %s", path)
	request := streaming.Request{
		Path:        path,
		Method:      http.MethodGet,
		RangeHeader: "bytes=0-16777215", // 16MB
	}

	resp, err := m.streamer.Stream(ctx, request)
	if err != nil {
		log.Printf("[hls] failed to probe audio streams: %v", err)
		return nil, false, true, nil // Assume compatible on error
	}
	if resp.Body == nil {
		resp.Close()
		return nil, false, true, nil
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
		"-select_streams", "a",
		"-show_entries", "stream=index,codec_name",
		"-of", "json",
		"-i", "pipe:0",
	}

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	cmd.Stdin = pr

	output, err := cmd.Output()
	if err != nil {
		pw.CloseWithError(err)
		log.Printf("[hls] ffprobe audio failed: %v", err)
		return nil, false, true, nil // Assume compatible on error
	}

	// Parse JSON output
	var result struct {
		Streams []struct {
			Index     int    `json:"index"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		log.Printf("[hls] failed to parse ffprobe output: %v", err)
		return nil, false, true, nil
	}

	compatibleCodecs := map[string]bool{
		"aac":  true,
		"ac3":  true,
		"eac3": true,
		"mp3":  true,
	}

	streams = make([]audioStreamInfo, 0, len(result.Streams))
	for _, stream := range result.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		streams = append(streams, audioStreamInfo{Index: stream.Index, Codec: codec})
		if IsIncompatibleAudioCodec(codec) {
			hasTrueHD = true
		}
		if compatibleCodecs[codec] {
			hasCompatibleAudio = true
		}
	}

	log.Printf("[hls] audio probe results: hasIncompatibleAudio=%v hasCompatibleAudio=%v codecs=%d",
		hasTrueHD, hasCompatibleAudio, len(result.Streams))

	return streams, hasTrueHD, hasCompatibleAudio, nil
}

// probeAudioStreamsFromURL probes audio streams directly from an external URL
func (m *HLSManager) probeAudioStreamsFromURL(ctx context.Context, url string) (streams []audioStreamInfo, hasTrueHD bool, hasCompatibleAudio bool, err error) {
	log.Printf("[hls] probing audio streams from external URL: %s", requestsecurity.URLForLog(url))

	// Use 60 second timeout for external URLs (need to download data over network)
	probeCtx, probeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer probeCancel()

	args := []string{
		"-v", "error",
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-select_streams", "a",
		"-show_entries", "stream=index,codec_name",
		"-of", "json",
		"-i", url,
	}
	args = append(m.externalFFmpegHeaders(url), args...)

	cmd := exec.CommandContext(probeCtx, m.ffprobePath, args...)
	output, err := cmd.Output()
	if err != nil {
		log.Printf("[hls] ffprobe audio from URL failed: %v", err)
		return nil, false, true, nil // Assume compatible on error
	}

	var result struct {
		Streams []struct {
			Index     int    `json:"index"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		log.Printf("[hls] failed to parse ffprobe audio output from URL: %v", err)
		return nil, false, true, nil
	}

	compatibleCodecs := map[string]bool{
		"aac":  true,
		"ac3":  true,
		"eac3": true,
		"mp3":  true,
	}

	streams = make([]audioStreamInfo, 0, len(result.Streams))
	for _, stream := range result.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		streams = append(streams, audioStreamInfo{Index: stream.Index, Codec: codec})
		if IsIncompatibleAudioCodec(codec) {
			hasTrueHD = true
		}
		if compatibleCodecs[codec] {
			hasCompatibleAudio = true
		}
	}

	log.Printf("[hls] audio probe from URL results: hasIncompatibleAudio=%v hasCompatibleAudio=%v codecs=%d",
		hasTrueHD, hasCompatibleAudio, len(result.Streams))

	return streams, hasTrueHD, hasCompatibleAudio, nil
}
