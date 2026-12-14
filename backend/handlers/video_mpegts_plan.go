package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"novastream/internal/streamheaders"
	"novastream/models"
)

// audioTranscodingDisabled reports the server-wide "Disable Audio Transcoding" setting.
func (h *VideoHandler) audioTranscodingDisabled() bool {
	if h.configManager == nil {
		return false
	}
	settings, err := h.configManager.Load()
	return err == nil && settings.Transmux.DisableAudioTranscoding
}

// dlnaEncodeCaps returns the hardware encode capabilities for the DLNA MPEG-TS
// transcode. The HLS manager already caches detection and honours the configured
// preference, so reuse it; when transmux is disabled globally no manager exists,
// so detect once and remember it.
func (h *VideoHandler) dlnaEncodeCaps() HWAccelCaps {
	if h.hlsManager != nil {
		return h.hlsManager.hwAccelCaps()
	}
	h.dlnaCapsOnce.Do(func() {
		h.dlnaCaps = detectHWAccel(h.ffmpegPath, currentHWAccelPreference(h.configManager))
	})
	return h.dlnaCaps
}

// buildMpegTsPlan produces the H.264/AC3 MPEG-TS transcode plan for legacy DLNA
// renderers.
func (h *VideoHandler) buildMpegTsPlan(meta *ffprobeOutput, inputSpecifier, fallbackReason string) transmuxPlan {
	plan := transmuxPlan{
		container: outputMpegTs,
		videoMap:  "0:v:0",
		audio: audioPlan{
			mode:   audioPlanTranscode,
			reason: "dlna avc-ts renderers require ac3 audio",
		},
	}
	in := mpegTsEncodeInput{
		inputURL: inputSpecifier,
		videoMap: plan.videoMap,
		// The "?" keeps ffmpeg from failing outright on a video-only source.
		audioMap: "0:a:0?",
	}

	if meta == nil {
		if reason := strings.TrimSpace(fallbackReason); reason != "" {
			plan.audio.reason = reason
		}
		plan.args = buildMpegTsArgs(in, h.dlnaEncodeCaps())
		return plan
	}

	plan.usedProbe = true
	plan.duration = parseFloat(meta.Format.Duration)

	if stream := selectPrimaryVideoStream(meta); stream != nil {
		plan.videoMap = fmt.Sprintf("0:%d", stream.Index)
		plan.videoCodec = strings.ToLower(strings.TrimSpace(stream.CodecName))
		hasDV, dvProfile, _ := detectDolbyVision(stream)
		plan.hasDolbyVision = hasDV
		plan.dolbyVisionProfile = dvProfile
		in.videoMap = plan.videoMap
		in.sourceWidth = stream.Width
		in.sourceHeight = stream.Height
		in.hdr, in.sourceTransfer = sourceNeedsToneMapping(stream)
	}

	// Reuse the shared track selection so the renderer hears the same audio the
	// app would have picked, then re-encode whatever it lands on to AC3.
	if audio := determineAudioPlan(meta, false); audio.stream != nil {
		plan.audio.stream = audio.stream
		plan.audio.reason = fmt.Sprintf("transcoding audio codec %s to ac3 for dlna renderer", audio.codec())
		in.audioMap = fmt.Sprintf("0:%d", audio.stream.Index)
		in.audioChannels = audio.stream.Channels
	} else {
		plan.audio = audioPlan{mode: audioPlanNone, reason: "no audio streams detected"}
		in.audioMap = ""
	}

	plan.args = buildMpegTsArgs(in, h.dlnaEncodeCaps())
	return plan
}

func shouldTagHevcAsHvc1(codec string) bool {
	value := strings.ToLower(strings.TrimSpace(codec))
	if value == "" {
		return false
	}
	if value == "hevc" || value == "h265" {
		return true
	}
	return strings.HasPrefix(value, "hevc")
}

func extractDolbyVisionConfiguration(stream *ffprobeStream) *models.DolbyVisionConfiguration {
	if stream == nil {
		return nil
	}
	for _, sd := range stream.SideDataList {
		sdType := strings.ToLower(strings.TrimSpace(sd.SideDataType))
		if !strings.Contains(sdType, "dovi") && !strings.Contains(sdType, "dolby") {
			continue
		}
		return &models.DolbyVisionConfiguration{
			StreamIndex:             stream.Index,
			PixelFormat:             strings.TrimSpace(stream.PixFmt),
			VersionMajor:            sd.DVVersionMajor,
			VersionMinor:            sd.DVVersionMinor,
			Profile:                 sd.DVProfile,
			Level:                   sd.DVLevel,
			RPUPresentFlag:          sd.RPUPresentFlag,
			ELPresentFlag:           sd.ELPresentFlag,
			BLPresentFlag:           sd.BLPresentFlag,
			BLSignalCompatibilityID: sd.DVBLSignalCompatibilityID,
		}
	}
	return nil
}

func detectDolbyVision(stream *ffprobeStream) (hasDV bool, dvProfile string, hdrFormat string) {
	if stream == nil {
		return false, "", ""
	}

	codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
	if codec != "hevc" && !strings.HasPrefix(codec, "hevc") && codec != "h265" {
		return false, "", ""
	}

	// Check for Dolby Vision via side data
	if config := extractDolbyVisionConfiguration(stream); config != nil {
		profileStr := fmt.Sprintf("dvhe.%02d.%02d", config.Profile, config.Level)
		videoTracef("[video] Dolby Vision detected: profile=%d level=%d version=%d.%d rpu=%d el=%d bl=%d bl_compat_id=%d (%s)",
			config.Profile, config.Level, config.VersionMajor, config.VersionMinor,
			config.RPUPresentFlag, config.ELPresentFlag, config.BLPresentFlag, config.BLSignalCompatibilityID, profileStr)

		// Determine if this profile has HDR10 fallback
		// Profile 8 with bl_compat_id=1 or 2 has HDR10 base layer
		// Profile 5 is dual-layer without HDR10 fallback
		hasHDR10Fallback := config.Profile == 8 && (config.BLSignalCompatibilityID == 1 || config.BLSignalCompatibilityID == 2)
		if hasHDR10Fallback {
			videoTracef("[video] Dolby Vision profile %d has HDR10 compatible base layer (bl_compat_id=%d)",
				config.Profile, config.BLSignalCompatibilityID)
		} else if config.Profile == 5 {
			videoTracef("[video] Dolby Vision profile 5 detected - dual-layer without HDR10 fallback")
		} else if config.Profile == 7 {
			videoTracef("[video] Dolby Vision profile 7 detected - MEL/FEL enhancement layer")
		}

		return true, profileStr, "DV"
	}

	// Check profile for Dolby Vision markers
	profile := strings.ToLower(strings.TrimSpace(stream.Profile))
	if strings.Contains(profile, "dv") || strings.Contains(profile, "dolby") {
		videoTracef("[video] Dolby Vision detected via profile: %s", stream.Profile)
		return true, profile, "DV"
	}

	// Check color transfer for HDR indicators (not DV, but related)
	transfer := strings.ToLower(strings.TrimSpace(stream.ColorTransfer))
	if transfer == "smpte2084" {
		// PQ curve - HDR10
		return false, "", "HDR10"
	} else if transfer == "arib-std-b67" {
		// HLG
		return false, "", "HLG"
	}

	return false, "", ""
}

func isDolbyVisionProfile7(profile string) bool {
	profile = strings.ToLower(strings.TrimSpace(profile))
	if profile == "" {
		return false
	}

	// Match dvhe.07.XX format (new detailed format)
	if strings.HasPrefix(profile, "dvhe.07") {
		return true
	}

	// Fallback for other metadata formats (e.g., "profile 7", "p7")
	if strings.Contains(profile, "profile 7") || strings.Contains(profile, "p7") {
		return true
	}

	return false
}

func computeMovflags(plan audioPlan) string {
	flags := []string{
		"frag_keyframe",
		"separate_moof",
		"omit_tfhd_offset",
		"default_base_moof",
	}
	if shouldIncludeEmptyMoov(plan) {
		flags = append(flags, "empty_moov")
	}
	return strings.Join(flags, "+")
}

func shouldIncludeEmptyMoov(plan audioPlan) bool {
	if plan.mode == audioPlanCopy {
		codec := plan.codec()
		if codec == "ac3" || codec == "eac3" {
			return false
		}
	}
	return true
}

func (h *VideoHandler) runFFProbe(ctx context.Context, inputSpecifier string, reader io.Reader) (*ffprobeOutput, error) {
	return h.runFFProbeWithHeaders(ctx, inputSpecifier, reader, nil)
}

func (h *VideoHandler) runFFProbeWithHeaders(ctx context.Context, inputSpecifier string, reader io.Reader, requestHeaders map[string]string) (*ffprobeOutput, error) {
	if h.ffprobePath == "" {
		return nil, errors.New("ffprobe not configured")
	}

	// Use longer timeout for external URLs (need to download data over network)
	timeout := ffprobeTimeout
	if strings.HasPrefix(inputSpecifier, "http://") || strings.HasPrefix(inputSpecifier, "https://") {
		timeout = 60 * time.Second
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{
		"-v", "error",
		"-probesize", "1000000", // 1MB (faster startup)
		"-analyzeduration", "500000", // 0.5s (faster startup)
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-print_format", "json",
		"-show_streams",
		"-show_chapters",
		"-show_format",
	}
	if reader == nil {
		header := streamheaders.FFmpegValue(requestHeaders)
		if authHeader := h.externalUsenetWebDAVAuthHeader(inputSpecifier); authHeader != "" {
			header += authHeader
		}
		if header != "" {
			args = append(args, "-headers", header)
		}
	}
	if reader != nil {
		args = append(args, "-i", "pipe:0")
	} else {
		args = append(args, "-i", inputSpecifier)
	}

	cmd := exec.CommandContext(probeCtx, h.ffprobePath, args...)
	if reader != nil {
		cmd.Stdin = reader
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("ffprobe timeout after %s", timeout)
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("ffprobe error: %s", errMsg)
		}
		return nil, err
	}

	var parsed ffprobeOutput
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		return nil, fmt.Errorf("parse ffprobe output: %w", err)
	}
	return &parsed, nil
}
