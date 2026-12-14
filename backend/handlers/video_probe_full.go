package handlers

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

// ProbeVideoFull performs a single ffprobe call to get both HDR detection and stream metadata.
// This consolidates ProbeVideoPath and ProbeVideoMetadata into one call for efficiency.
// Results are cached in HLSManager.probeCache to avoid redundant probes between prequeue and HLS.
func (h *VideoHandler) ProbeVideoFull(ctx context.Context, path string) (*VideoFullResult, error) {
	if h == nil {
		return nil, errors.New("video handler is nil")
	}
	if h.ffprobePath == "" {
		return nil, errors.New("ffprobe not configured")
	}

	// Clean the path
	cleanPath := path
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}

	// Check shared cache first (via HLSManager)
	if h.hlsManager != nil {
		if cached := h.hlsManager.GetCachedProbe(cleanPath); cached != nil {
			videoTracef("[video] ProbeVideoFull: using cached probe for path=%q", cleanPath)
			return h.unifiedProbeToVideoFull(cached), nil
		}
	}

	videoTracef("[video] ProbeVideoFull: probing path=%q (unified HDR + metadata)", cleanPath)

	var meta *ffprobeOutput

	// For external URLs, probe directly
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		m, err := h.runFFProbe(ctx, cleanPath, nil)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				videoTracef("[video] ProbeVideoFull: ffprobe external URL failed for %q: %v", cleanPath, err)
			}
			return nil, err
		}
		meta = m
	} else if h.streamer != nil {
		m, err := h.runFFProbeFromProvider(ctx, cleanPath)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				videoTracef("[video] ProbeVideoFull: ffprobe via provider failed for %q: %v", cleanPath, err)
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

	plan := determineAudioPlanWithLanguage(meta, false, "")
	metadataResponse := composeMetadataResponse(meta, cleanPath, plan)
	h.setCachedMetadata(cleanPath, &metadataResponse)

	result := &VideoFullResult{
		AudioStreams:    make([]AudioStreamInfo, 0),
		SubtitleStreams: make([]SubtitleStreamInfo, 0),
	}

	// Extract duration from format
	if meta.Format.Duration != "" {
		if dur, err := strconv.ParseFloat(meta.Format.Duration, 64); err == nil {
			result.Duration = dur
		}
	}

	// Extract HDR info and video codec from primary video stream
	stream := selectPrimaryVideoStream(meta)
	if stream != nil {
		// Extract video codec for compatibility detection
		result.VideoCodec = strings.ToLower(strings.TrimSpace(stream.CodecName))
		result.VideoPixFmt = strings.ToLower(strings.TrimSpace(stream.PixFmt))
		result.VideoProfile = strings.ToLower(strings.TrimSpace(stream.Profile))
		result.VideoWidth = stream.Width
		result.VideoHeight = stream.Height
		result.VideoLevel = stream.Level
		result.AvgFrameRate = strings.TrimSpace(stream.AvgFrameRate)
		result.VideoParamSetsMissing = hevcParamSetsMissing(result.VideoCodec, stream.ExtradataSize)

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
		}
		result.HasHLG = colorTransfer == "arib-std-b67"
	}

	// Extract audio and subtitle stream info
	for i := range meta.Streams {
		s := &meta.Streams[i]
		codecType := strings.ToLower(strings.TrimSpace(s.CodecType))

		switch codecType {
		case "audio":
			codec := strings.ToLower(strings.TrimSpace(s.CodecName))
			info := AudioStreamInfo{
				Index:    s.Index,
				Codec:    codec,
				Profile:  strings.TrimSpace(s.Profile),
				Language: normalizeTag(s.Tags, "language"),
				Title:    normalizeTag(s.Tags, "title"),
				Channels: s.Channels,
			}
			result.AudioStreams = append(result.AudioStreams, info)

			// Detect TrueHD and other incompatible audio codecs
			if codec == "truehd" || codec == "dts" || strings.HasPrefix(codec, "dts-") ||
				codec == "dts_hd" || codec == "dts-hd" || codec == "dtshd" {
				result.HasTrueHD = true
			}
			// Check for compatible codecs
			if _, ok := copyableAudioCodecs[codec]; ok {
				result.HasCompatibleAudio = true
			}

		case "subtitle":
			codecName := strings.ToLower(strings.TrimSpace(s.CodecName))
			textSubtitleCodecs := map[string]bool{
				"subrip": true, "srt": true, "ass": true, "ssa": true,
				"webvtt": true, "vtt": true, "mov_text": true, "text": true,
				"ttml": true, "sami": true, "microdvd": true, "jacosub": true,
				"mpl2": true, "pjs": true, "realtext": true, "stl": true,
				"subviewer": true, "subviewer1": true, "vplayer": true,
			}
			bitmapSubtitleCodecs := map[string]bool{
				"hdmv_pgs_subtitle": true, "pgssub": true, "pgs": true,
				"dvd_subtitle": true, "dvdsub": true,
				"dvb_subtitle": true, "dvbsub": true,
				"xsub": true,
			}
			if !textSubtitleCodecs[codecName] && !bitmapSubtitleCodecs[codecName] {
				// Skip completely unknown subtitle formats
				continue
			}
			isForced := false
			isDefault := false
			if s.Disposition != nil {
				if f, ok := s.Disposition["forced"]; ok && f > 0 {
					isForced = true
				}
				if d, ok := s.Disposition["default"]; ok && d > 0 {
					isDefault = true
				}
			}
			info := SubtitleStreamInfo{
				Index:     s.Index,
				Codec:     codecName,
				Language:  normalizeTag(s.Tags, "language"),
				Title:     normalizeTag(s.Tags, "title"),
				IsForced:  isForced,
				IsDefault: isDefault,
			}
			result.SubtitleStreams = append(result.SubtitleStreams, info)
		}
	}

	videoTracef("[video] ProbeVideoFull: DV=%v HDR10=%v dvProfile=%q TrueHD=%v compatAudio=%v audioStreams=%d subStreams=%d videoCodec=%s",
		result.HasDolbyVision, result.HasHDR10, result.DolbyVisionProfile,
		result.HasTrueHD, result.HasCompatibleAudio,
		len(result.AudioStreams), len(result.SubtitleStreams), result.VideoCodec)

	// Cache the result for shared use between prequeue and HLS
	if h.hlsManager != nil {
		h.hlsManager.CacheProbe(cleanPath, h.videoFullToUnifiedProbe(result))
	}

	return result, nil
}

// unifiedProbeToVideoFull converts a cached UnifiedProbeResult to VideoFullResult
func (h *VideoHandler) unifiedProbeToVideoFull(cached *UnifiedProbeResult) *VideoFullResult {
	result := &VideoFullResult{
		Duration:                 cached.Duration,
		VideoCodec:               cached.VideoCodec,
		VideoPixFmt:              cached.VideoPixFmt,
		VideoProfile:             cached.VideoProfile,
		VideoWidth:               cached.VideoWidth,
		VideoHeight:              cached.VideoHeight,
		VideoLevel:               cached.VideoLevel,
		AvgFrameRate:             cached.AvgFrameRate,
		VideoParamSetsMissing:    cached.VideoParamSetsMissing,
		HasDolbyVision:           cached.HasDolbyVision,
		HasHDR10:                 cached.HasHDR10,
		HasHLG:                   cached.HasHLG,
		DolbyVisionProfile:       cached.DolbyVisionProfile,
		DolbyVisionConfiguration: cached.DolbyVisionConfiguration,
		HasTrueHD:                cached.HasTrueHD,
		HasCompatibleAudio:       cached.HasCompatibleAudio,
		AudioStreams:             make([]AudioStreamInfo, 0, len(cached.AudioStreams)),
		SubtitleStreams:          make([]SubtitleStreamInfo, 0, len(cached.SubtitleStreams)),
	}

	// Convert audio streams
	for _, as := range cached.AudioStreams {
		result.AudioStreams = append(result.AudioStreams, AudioStreamInfo{
			Index:    as.Index,
			Codec:    as.Codec,
			Profile:  as.Profile,
			Language: as.Language,
			Title:    as.Title,
			Channels: as.Channels,
		})
	}

	// Convert subtitle streams
	for _, ss := range cached.SubtitleStreams {
		result.SubtitleStreams = append(result.SubtitleStreams, SubtitleStreamInfo{
			Index:     ss.Index,
			Codec:     ss.Codec,
			Language:  ss.Language,
			Title:     ss.Title,
			IsForced:  ss.IsForced,
			IsDefault: ss.IsDefault,
		})
	}

	return result
}

// videoFullToUnifiedProbe converts a VideoFullResult to UnifiedProbeResult for caching
func (h *VideoHandler) videoFullToUnifiedProbe(result *VideoFullResult) *UnifiedProbeResult {
	cached := &UnifiedProbeResult{
		Duration:                 result.Duration,
		VideoCodec:               result.VideoCodec,
		VideoPixFmt:              result.VideoPixFmt,
		VideoProfile:             result.VideoProfile,
		VideoWidth:               result.VideoWidth,
		VideoHeight:              result.VideoHeight,
		VideoLevel:               result.VideoLevel,
		AvgFrameRate:             result.AvgFrameRate,
		VideoParamSetsMissing:    result.VideoParamSetsMissing,
		HasDolbyVision:           result.HasDolbyVision,
		HasHDR10:                 result.HasHDR10,
		HasHLG:                   result.HasHLG,
		DolbyVisionProfile:       result.DolbyVisionProfile,
		DolbyVisionConfiguration: result.DolbyVisionConfiguration,
		HasTrueHD:                result.HasTrueHD,
		HasCompatibleAudio:       result.HasCompatibleAudio,
		AudioStreams:             make([]audioStreamInfo, 0, len(result.AudioStreams)),
		SubtitleStreams:          make([]subtitleStreamInfo, 0, len(result.SubtitleStreams)),
	}

	// Convert audio streams
	for _, as := range result.AudioStreams {
		cached.AudioStreams = append(cached.AudioStreams, audioStreamInfo{
			Index:    as.Index,
			Codec:    as.Codec,
			Profile:  as.Profile,
			Language: as.Language,
			Title:    as.Title,
			Channels: as.Channels,
		})
	}

	// Convert subtitle streams
	for _, ss := range result.SubtitleStreams {
		cached.SubtitleStreams = append(cached.SubtitleStreams, subtitleStreamInfo{
			Index:     ss.Index,
			Codec:     ss.Codec,
			Language:  ss.Language,
			Title:     ss.Title,
			IsForced:  ss.IsForced,
			IsDefault: ss.IsDefault,
		})
	}

	return cached
}
