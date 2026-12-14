package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"novastream/models"
)

// GetSubtitleExtractManager returns the subtitle extract manager for pre-extraction.
func (h *VideoHandler) GetSubtitleExtractManager() *SubtitleExtractManager {
	if h == nil {
		return nil
	}
	return h.subtitleExtractManager
}

// CreateHLSSession implements the HLSCreator interface for prequeue.
// This creates an HLS session for HDR content so the frontend can use native player.
func (h *VideoHandler) CreateHLSSession(ctx context.Context, path string, hasDV bool, dvProfile string, hasHDR bool, audioTrackIndex int, subtitleTrackIndex int, profileID string, startOffset float64, prequeueType string) (*HLSSessionResult, error) {
	if h == nil {
		return nil, errors.New("video handler is nil")
	}
	if h.hlsManager == nil {
		return nil, errors.New("HLS manager not configured")
	}

	log.Printf("[video] CreateHLSSession: creating session for path=%q hasDV=%v dvProfile=%s hasHDR=%v audioTrack=%d subtitleTrack=%d startOffset=%.2f", path, hasDV, dvProfile, hasHDR, audioTrackIndex, subtitleTrackIndex, startOffset)

	// Check HDR/DV policy and handle DV stripping
	if hasDV && dvProfile != "" {
		hdrDVPolicy := h.getHDRDVPolicy(profileID, "") // clientID not available in prequeue path
		dvProfileNum := parseDVProfileNumber(dvProfile)

		if hdrDVPolicy == models.HDRDVPolicyIncludeHDR && (dvProfileNum == 7 || dvProfileNum == 8) {
			// Strip DV metadata when policy is "hdr" - use HDR10 base layer
			log.Printf("[video] CreateHLSSession: HDRDVPolicy 'hdr': stripping DV metadata for profile %d, using HDR10 base layer for path=%q", dvProfileNum, path)
			hasDV = false
			dvProfile = ""
			hasHDR = true
		} else if isDolbyVisionProfile7(dvProfile) {
			// Unconditional fallback for Profile 7 (enhancement layers incompatible with many devices)
			log.Printf("[video] CreateHLSSession: Dolby Vision profile 7 detected for path=%q; falling back to HDR10-only HLS output", path)
			hasDV = false
			dvProfile = ""
			hasHDR = true
		}
	}

	session, err := h.hlsManager.CreateSession(ctx, path, path, hasDV, dvProfile, hasHDR, false, startOffset, 0, audioTrackIndex, subtitleTrackIndex, profileID, "", "", false, prequeueType, "", 0, "")
	if err != nil {
		return nil, fmt.Errorf("failed to create HLS session: %w", err)
	}

	return &HLSSessionResult{
		SessionID:   session.ID,
		PlaylistURL: "/video/hls/" + session.ID + "/stream.m3u8",
	}, nil
}

// ProbeVideoPath implements the VideoProber interface for HDR detection.
// This allows the prequeue handler to detect Dolby Vision and HDR10 content.
func (h *VideoHandler) ProbeVideoPath(ctx context.Context, path string) (*VideoProbeResult, error) {
	if h == nil {
		return nil, errors.New("video handler is nil")
	}
	if h.ffprobePath == "" {
		return nil, errors.New("ffprobe not configured")
	}

	// Clean the path (same logic as ProbeVideo HTTP handler)
	// Note: external URLs (http://, https://) are not modified
	cleanPath := path
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}

	videoTracef("[video] ProbeVideoPath: probing path=%q for HDR detection", cleanPath)

	var meta *ffprobeOutput

	// For external URLs, probe directly without requiring a stream provider
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		videoTracef("[video] ProbeVideoPath: external URL detected, probing directly")
		m, err := h.runFFProbe(ctx, cleanPath, nil)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				videoTracef("[video] ProbeVideoPath: ffprobe external URL failed for %q: %v", cleanPath, err)
			}
			return nil, err
		}
		meta = m
	} else if h.streamer != nil {
		m, err := h.runFFProbeFromProvider(ctx, cleanPath)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				videoTracef("[video] ProbeVideoPath: ffprobe via provider failed for %q: %v", cleanPath, err)
			}
			return nil, err
		}
		meta = m
	} else {
		return nil, errors.New("no stream provider configured")
	}

	if meta == nil {
		return nil, errors.New("ffprobe returned no metadata")
	}

	result := &VideoProbeResult{
		HasDolbyVision:     false,
		HasHDR10:           false,
		DolbyVisionProfile: "",
	}

	// Check the primary video stream for HDR content
	stream := selectPrimaryVideoStream(meta)
	if stream == nil {
		videoTracef("[video] ProbeVideoPath: no video stream found in %q", cleanPath)
		return result, nil
	}

	// Detect Dolby Vision
	hasDV, dvProfile, _ := detectDolbyVision(stream)
	result.HasDolbyVision = hasDV
	result.DolbyVisionProfile = dvProfile
	result.DolbyVisionConfiguration = extractDolbyVisionConfiguration(stream)

	// Detect HDR10 (PQ transfer with BT.2020)
	colorTransfer := strings.ToLower(strings.TrimSpace(stream.ColorTransfer))
	colorPrimaries := strings.ToLower(strings.TrimSpace(stream.ColorPrimaries))
	if colorTransfer == "smpte2084" && colorPrimaries == "bt2020" {
		result.HasHDR10 = true
		videoTracef("[video] ProbeVideoPath: HDR10 detected (PQ + BT.2020)")
	}

	if result.HasDolbyVision {
		videoTracef("[video] ProbeVideoPath: Dolby Vision detected, profile=%s", result.DolbyVisionProfile)
	}

	return result, nil
}

// ProbeVideoMetadata implements the VideoMetadataProber interface for track selection.
// This allows the prequeue handler to get audio/subtitle stream info for preference matching.
func (h *VideoHandler) ProbeVideoMetadata(ctx context.Context, path string) (*VideoMetadataResult, error) {
	if h == nil {
		return nil, errors.New("video handler is nil")
	}
	if h.ffprobePath == "" {
		return nil, errors.New("ffprobe not configured")
	}

	// Clean the path (same logic as ProbeVideo HTTP handler)
	// Note: external URLs (http://, https://) are not modified
	cleanPath := path
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}

	videoTracef("[video] ProbeVideoMetadata: probing path=%q for track metadata", cleanPath)

	var meta *ffprobeOutput

	// For external URLs, probe directly without requiring a stream provider
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		videoTracef("[video] ProbeVideoMetadata: external URL detected, probing directly")
		m, err := h.runFFProbe(ctx, cleanPath, nil)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				videoTracef("[video] ProbeVideoMetadata: ffprobe external URL failed for %q: %v", cleanPath, err)
			}
			return nil, err
		}
		meta = m
	} else if h.streamer != nil {
		m, err := h.runFFProbeFromProvider(ctx, cleanPath)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				videoTracef("[video] ProbeVideoMetadata: ffprobe via provider failed for %q: %v", cleanPath, err)
			}
			return nil, err
		}
		meta = m
	} else {
		return nil, errors.New("no stream provider configured")
	}

	result := &VideoMetadataResult{
		AudioStreams:    make([]AudioStreamInfo, 0),
		SubtitleStreams: make([]SubtitleStreamInfo, 0),
	}

	// Extract audio and subtitle stream info
	for i := range meta.Streams {
		stream := &meta.Streams[i]
		codecType := strings.ToLower(strings.TrimSpace(stream.CodecType))

		switch codecType {
		case "audio":
			info := AudioStreamInfo{
				Index:    stream.Index,
				Codec:    strings.ToLower(strings.TrimSpace(stream.CodecName)),
				Profile:  strings.TrimSpace(stream.Profile),
				Language: normalizeTag(stream.Tags, "language"),
				Title:    normalizeTag(stream.Tags, "title"),
				Channels: stream.Channels,
			}
			result.AudioStreams = append(result.AudioStreams, info)

		case "subtitle":
			// Only include text-based subtitle codecs that can be converted to WebVTT
			codecName := strings.ToLower(strings.TrimSpace(stream.CodecName))
			textSubtitleCodecs := map[string]bool{
				"subrip": true, "srt": true, "ass": true, "ssa": true,
				"webvtt": true, "vtt": true, "mov_text": true, "text": true,
				"ttml": true, "sami": true, "microdvd": true, "jacosub": true,
				"mpl2": true, "pjs": true, "realtext": true, "stl": true,
				"subviewer": true, "subviewer1": true, "vplayer": true,
			}
			if !textSubtitleCodecs[codecName] {
				// Skip bitmap/unsupported subtitle formats
				continue
			}
			isForced := false
			isDefault := false
			if stream.Disposition != nil {
				if f, ok := stream.Disposition["forced"]; ok && f > 0 {
					isForced = true
				}
				if d, ok := stream.Disposition["default"]; ok && d > 0 {
					isDefault = true
				}
			}
			info := SubtitleStreamInfo{
				Index:     stream.Index,
				Codec:     codecName,
				Language:  normalizeTag(stream.Tags, "language"),
				Title:     normalizeTag(stream.Tags, "title"),
				IsForced:  isForced,
				IsDefault: isDefault,
			}
			result.SubtitleStreams = append(result.SubtitleStreams, info)
		}
	}

	videoTracef("[video] ProbeVideoMetadata: found %d audio streams, %d subtitle streams", len(result.AudioStreams), len(result.SubtitleStreams))

	return result, nil
}
