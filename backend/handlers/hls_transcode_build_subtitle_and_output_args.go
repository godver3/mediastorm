package handlers

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

func (tr *transcodeRun) buildSubtitleAndOutputArgs() (done bool) {

	// Pin the video PTS to a ~0 origin so the same-pass WebVTT (also 0-based) aligns with the
	// video timeline the player exposes. The subtitle itself is added as a second output below.
	if tr.webSubtitleRendition {
		tr.args = append(tr.args, "-muxpreload", "0", "-muxdelay", "0")
	}

	// Whatever the flags above settled on, state the resulting TS origin once. `-muxpreload 0`
	// pins it to zero; otherwise the muxer preloads by its default 1.4s, and a stable cast
	// timeline adds the `-output_ts_offset` applied earlier. A sidecar VTT is 0-based either way,
	// so this is exactly the correction its response has to carry.
	subtitleTimestampBase := mpegtsDefaultPreloadSeconds
	if tr.webSubtitleRendition {
		subtitleTimestampBase = 0
	}
	if tr.stableCastMode && tr.castSegmentStartNumber > 0 {
		subtitleTimestampBase += float64(tr.castSegmentStartNumber) * hlsSegmentDuration
	}
	tr.session.mu.Lock()
	tr.session.SubtitleTimestampBaseSeconds = subtitleTimestampBase
	tr.session.mu.Unlock()

	// Subtitle handling: All subtitles are served via sidecar VTT files for consistent overlay rendering.
	// - fMP4 (Dolby Vision/HDR): Extract ALL text-based tracks upfront as additional ffmpeg outputs
	// - MPEG-TS: On-demand extraction via extractSubtitleTrack when a track is requested
	type sidecarSubtitle struct {
		streamIndex int    // Absolute stream index (for -map 0:N)
		codec       string // Codec name
	}
	var sidecarSubtitles []sidecarSubtitle

	// All subtitles are served via sidecar VTT files (on-demand extraction).
	// For fMP4, we also do upfront extraction as additional ffmpeg outputs.
	// For MPEG-TS, we skip embedding entirely and rely on sidecar extraction.
	// Extract ALL text-based subtitle tracks to sidecar VTT files during streaming
	// This allows track switching without re-downloading the source file
	// Works for both fMP4 and MPEG-TS - progressive extraction with flush_packets
	for _, stream := range tr.subtitleStreams {
		if !isTextSubtitleCodec(stream.Codec) {
			log.Printf("[hls] session %s: skipping non-text subtitle stream %d (codec=%q) for sidecar extraction",
				tr.session.ID, stream.Index, stream.Codec)
			continue
		}
		sidecarSubtitles = append(sidecarSubtitles, sidecarSubtitle{
			streamIndex: stream.Index,
			codec:       stream.Codec,
		})
	}
	if len(sidecarSubtitles) > 0 {
		log.Printf("[hls] session %s: will extract %d text-based subtitle tracks to sidecar VTT files",
			tr.session.ID, len(sidecarSubtitles))
	} else if len(tr.subtitleStreams) > 0 {
		log.Printf("[hls] session %s: no text-based subtitles found for sidecar extraction (%d non-text streams skipped)",
			tr.session.ID, len(tr.subtitleStreams))
	}

	// Update segment pattern with correct extension
	tr.segmentPattern = filepath.Join(tr.session.OutputDir, "segment%d"+tr.segmentExt)

	// Determine segment start number - normally 0, but for recovery we continue from where we left off
	tr.firstSegment = 0
	tr.session.mu.RLock()
	isRecovery := tr.session.RecoveryAttempts > 0
	configuredSegmentStart := tr.session.SegmentStartNumber
	tr.session.mu.RUnlock()

	if tr.stableCastMode || tr.stableCopyMode {
		// The numbering always follows the plan, including a recovery restart at
		// segment 0: neither a half-written segment0 file nor what a run before a
		// seek has left may shift it.
		tr.firstSegment = configuredSegmentStart
		log.Printf("[hls] session %s: stable cast timeline - starting from logical segment %d", tr.session.ID, tr.firstSegment)
	} else if isRecovery {
		// Find highest existing segment and start from the next one
		highestSegment := tr.m.findHighestSegmentNumber(tr.session)
		if highestSegment >= 0 {
			tr.firstSegment = highestSegment + 1
			log.Printf("[hls] session %s: recovery mode - starting from segment %d", tr.session.ID, tr.firstSegment)
		}
	}
	segmentStartNum := strconv.Itoa(tr.firstSegment)

	// Increase muxing queue size to prevent A/V desync under load
	// Default is 8 packets which can cause sync issues with variable bitrate streams
	if tr.session.audioTranscodingDisabled() {
		// Copied TrueHD and similar tracks are "experimental" for the muxers.
		tr.args = append(tr.args, "-strict", "experimental")
	}
	tr.args = append(tr.args, "-max_muxing_queue_size", "1024")

	// HLS output settings
	hlsInitTime := "1"
	if tr.stableCastMode {
		hlsInitTime = fmt.Sprintf("%.0f", hlsSegmentDuration)
	}
	if tr.stableCopyMode {
		// Cut exactly at the planned keyframes. The segment muxer lists each
		// segment in stream.m3u8 only once it is closed, which is how
		// ServeSegment knows a file is complete (see stableCopySegmentComplete);
		// the playlist clients see is built from the plan, not from this file.
		// Probed once per process (FFmpeg run): never while holding the lock.
		absoluteCutTimes := tr.m.segmentTimesAbsolute()
		runStarts := tr.session.copyStarts()
		cutTimes := stableCopySegmentTimes(runStarts, configuredSegmentStart, absoluteCutTimes)
		tr.session.setCopyRunSegments(len(runStarts))
		if tr.session.CopyPlan.FMP4 {
			tr.args = append(tr.args, stableCopyFMP4MuxerArgs()...)
		} else {
			tr.args = append(tr.args, "-f", "segment", "-segment_format", "mpegts")
		}
		if cutTimes != "" {
			tr.args = append(tr.args,
				"-segment_times", cutTimes,
				"-segment_time_delta", fmt.Sprintf("%.3f", stableCopyCutTolerance),
			)
		} else {
			tr.args = append(tr.args, "-segment_time", "86400") // last segment runs to the end
		}
		tr.args = append(tr.args,
			"-segment_start_number", segmentStartNum,
			"-segment_list", tr.playlistPath,
			"-segment_list_type", "m3u8",
			"-segment_list_size", "0",
			tr.segmentPattern,
		)
	} else if tr.needsFmp4 {
		// Use fMP4 segments for Dolby Vision and HDR10
		// iOS AVPlayer requires fMP4 for proper HEVC/HDR playback

		// First output: HLS stream with video and audio only
		// Use hls_init_time for shorter first segment (faster initial playback)
		tr.args = append(tr.args,
			"-f", "hls",
			"-hls_init_time", hlsInitTime,
			"-hls_time", "2", // Subsequent segments are 2s
			"-hls_list_size", "0",
			"-hls_playlist_type", "event",
			"-hls_flags", "independent_segments+temp_file",
			"-hls_segment_type", "fmp4",
			"-hls_fmp4_init_filename", "init.mp4",
			"-hls_segment_filename", tr.segmentPattern,
			"-movflags", "+faststart+frag_keyframe",
			"-start_number", segmentStartNum,
			tr.playlistPath,
		)

		if len(sidecarSubtitles) > 0 {
			log.Printf("[hls] session %s: %d subtitle tracks will be extracted on demand", tr.session.ID, len(sidecarSubtitles))
		}
	} else {
		// Use MPEG-TS segments for non-HDR content
		// Use hls_init_time for shorter first segment (faster initial playback)
		tr.args = append(tr.args,
			"-f", "hls",
			"-hls_init_time", hlsInitTime,
			"-hls_time", "2", // Subsequent segments are 2s
			"-hls_list_size", "0",
			"-hls_playlist_type", "event",
			"-hls_flags", "independent_segments+temp_file",
			"-hls_segment_type", "mpegts",
			"-hls_segment_filename", tr.segmentPattern,
			"-start_number", segmentStartNum,
			tr.playlistPath,
		)

		if len(sidecarSubtitles) > 0 {
			log.Printf("[hls] session %s: %d subtitle tracks will be extracted on demand", tr.session.ID, len(sidecarSubtitles))
		}
	}

	// The output plan is final here, so this is the one place that knows exactly
	// what the receiver will be handed. Record it on the session; the fetch
	// timeline grades it later without ever asking the device anything.
	tr.m.recordOutputPlan(tr.session, tr.videoCodec, tr.needsVideoTranscode, tr.useWebEncodePlan, tr.webEncodePlan,
		tr.audioStreams, tr.castPlanAudioCodec, tr.castPlanAudioChannels, tr.audioCopied)
	if tr.session.CastMode {
		castPlanVideoCodec := tr.videoCodec
		if tr.needsVideoTranscode {
			castPlanVideoCodec = "h264"
		}
		fingerprint := castVariantsForPlan(castVariantPlan{
			Fmp4:          tr.needsFmp4,
			VideoCodec:    castPlanVideoCodec,
			AudioCodec:    tr.castPlanAudioCodec,
			AudioChannels: tr.castPlanAudioChannels,
		})
		tr.session.mu.Lock()
		tr.session.castVariants = fingerprint
		tr.session.mu.Unlock()
		if fingerprint.empty() {
			log.Printf("[hls] session %s: cast output (fmp4=%v video=%q audio=%q channels=%d) matches no capability variant; playback will not be graded",
				tr.session.ID, tr.needsFmp4, castPlanVideoCodec, tr.castPlanAudioCodec, tr.castPlanAudioChannels)
		} else {
			log.Printf("[hls] session %s: cast output exercises variant %s (fmp4=%v video=%q audio=%q channels=%d)",
				tr.session.ID, fingerprint.Primary, tr.needsFmp4, castPlanVideoCodec, tr.castPlanAudioCodec, tr.castPlanAudioChannels)
		}
	}

	// Second output: the selected subtitle muxed to a single synced WebVTT file in THIS pass
	// (shares the video's -ss/timestamp rebasing). The web overlay fetches it via
	// subtitles_<index>.vtt and renders it with a zero offset. Named to match the path
	// ServeSubtitleTrack serves and clearSessionSegments clears on seek.
	if tr.webSubtitleRendition {
		syncedVTTPath := filepath.Join(tr.session.OutputDir, fmt.Sprintf("subtitles_%d.vtt", tr.webSubtitleAbsIndex))
		if !tr.session.CastMode {
			tr.args = append(tr.args,
				// Keep the media output's make_zero behavior, but do not let it shift this
				// WebVTT output by the duration of a cue that overlaps the seek point.
				"-avoid_negative_ts", "disabled",
			)
		}
		tr.args = append(tr.args,
			"-map", fmt.Sprintf("0:%d", tr.webSubtitleAbsIndex),
			"-c:s", "webvtt",
			"-flush_packets", "1",
			"-f", "webvtt",
			syncedVTTPath,
		)
	}

	ffmpegSetupStart := time.Now()
	log.Printf("[hls] session %s: starting FFmpeg with args: %v", tr.session.ID, tr.args)

	tr.cmd = exec.CommandContext(tr.ctx, tr.m.ffmpegPath, tr.args...)
	var pipeInput io.Reader
	if tr.usingPipe {
		var pipeReader io.Reader = tr.pipe

		if tr.requireMatroskaAlign {
			alignedReader, dropped, err := alignMatroskaCluster(pipeReader, matroskaMaxClusterScan)
			if err != nil {
				log.Printf("[hls] session %s: failed to locate matroska cluster sync within %d bytes: %v",
					tr.session.ID, matroskaMaxClusterScan, err)
				pipeReader = alignedReader
			} else {
				if dropped > 0 {
					log.Printf("[hls] session %s: aligned matroska cluster after discarding %d bytes", tr.session.ID, dropped)
				}
				pipeReader = alignedReader
			}
		}

		if len(tr.headerPrefix) > 0 {
			log.Printf("[hls] session %s: prepended %d bytes of container header to pipe input", tr.session.ID, len(tr.headerPrefix))
			pipeReader = io.MultiReader(bytes.NewReader(tr.headerPrefix), pipeReader)
		}

		// Wrap with throttled reader to slow down input when buffer gets too far ahead
		// This prevents excessive disk usage from segments generated faster than playback
		throttledPipe := newThrottledReader(pipeReader, tr.session)

		// Wrap with debug reader to track bytes read and detect when source stream ends
		debugPipe := newDebugReader(throttledPipe, tr.session.ID)
		pipeInput = debugPipe
		log.Printf("[hls] session %s: SOURCE_STREAM started (with throttling and debug reader)", tr.session.ID)
	}

	tr.stderr, tr.err = tr.cmd.StderrPipe()
	if tr.err != nil {
		log.Printf("[hls] session %s: failed to create stderr pipe: %v", tr.session.ID, tr.err)
		tr.ret0 = fmt.Errorf("stderr pipe: %w", tr.err)
		return true
	}

	var stdin io.WriteCloser
	if tr.usingPipe {
		if stdin, tr.err = tr.cmd.StdinPipe(); tr.err != nil {
			tr.ret0 = fmt.Errorf("stdin pipe: %w", tr.err)
			return true
		}
	}

	log.Printf("[hls] session %s: starting FFmpeg process", tr.session.ID)
	if err := tr.cmd.Start(); err != nil {
		log.Printf("[hls] session %s: FFmpeg start failed: %v", tr.session.ID, err)
		tr.ret0 = fmt.Errorf("ffmpeg start: %w", err)
		return true
	}
	if tr.usingPipe {
		tr.pipe.feed(stdin, pipeInput)
	}

	tr.session.mu.Lock()
	tr.session.FFmpegCmd = tr.cmd
	tr.session.FFmpegPID = tr.cmd.Process.Pid
	tr.session.runStartedAt = time.Now()
	tr.session.mu.Unlock()

	log.Printf("[hls] session %s: FFmpeg started (PID=%d) in %v", tr.session.ID, tr.cmd.Process.Pid, time.Since(ffmpegSetupStart))

	// Channel to signal DV metadata parsing errors (only used when DV is enabled)
	tr.dvErrorCh = make(chan struct{}, 1)
	tr.dvErrorDetected = false

	// Channel to signal hevc_metadata filter errors (malformed SEI data)
	tr.hdrMetadataErrorCh = make(chan struct{}, 1)
	tr.hdrMetadataErrorDetected = false
	return false
}
