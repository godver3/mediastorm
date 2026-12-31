package handlers

import (
	"fmt"
	"log"
	"math"
	"path/filepath"
	"strconv"
)

func (tr *transcodeRun) buildBaseArgs() {

	tr.playlistPath = filepath.Join(tr.session.OutputDir, "stream.m3u8")
	tr.segmentPattern = filepath.Join(tr.session.OutputDir, "segment%d.ts")

	// Reduce probe/analyze time for faster startup (default is 5MB/5s). A
	// local file (recordings) is cheap to read further, and an IPTV recording
	// can open with several seconds of audio from many tracks before the first
	// video packet: within 1MB FFmpeg never learns the video's size and the
	// muxer refuses to start ("dimensions not set"). Probing stops as soon as
	// every stream is known, so ordinary files start as fast as before.
	// Only recordings: other local inputs can be library files on NFS/SMB,
	// where a late stream (sparse subtitles) would make FFmpeg read far ahead.
	probeSize, analyzeDuration := "1000000", "500000" // 1MB, 0.5s
	if tr.directInputPath != "" && !isHTTPDirectURL(tr.directInputPath) && isRecordingSessionPath(tr.session) {
		probeSize, analyzeDuration = "50000000", "20000000" // 50MB, 20s
	}

	// Build FFmpeg args for HLS output with Dolby Vision support
	tr.args = []string{
		"-nostdin",
		"-y", // Overwrite output files - prevents race condition with on-demand subtitle extraction
		"-loglevel", "error",
		"-protocol_whitelist", "file,http,https,pipe,tcp,tls,crypto",
		"-probesize", probeSize,
		"-analyzeduration", analyzeDuration,
		// A/V sync flags: generate PTS if missing, discard corrupt packets
		"-fflags", "+genpts+discardcorrupt",
	}
	// NOTE: -strict unofficial is added AFTER -i as an output option (see below)
	// Placing it before -i doesn't enable writing dvcC boxes to the output

	// Seeking strategy:
	// - Small seeks (< 30s): OUTPUT seeking (-ss after -i) - accurate but reads from start
	// - Large seeks (>= 30s): INPUT seeking (-ss before -i) - uses HTTP Range to skip data
	const outputSeekThreshold = 30.0 // seconds

	// Determine up-front (these are computed in full detail further below too) whether the video
	// will be transcoded and whether a same-pass subtitle is being muxed, because both change the
	// seek strategy needed to keep the subtitle aligned with the video.
	videoWillTranscode := hlsWebVideoWillTranscode(tr.session.PlaybackTarget, tr.session.ProbeData) && !tr.stableCopyMode && !tr.session.NoVideoEncode
	if tr.stableCastMode {
		// Stable Cast timelines require deterministic two-second keyframe
		// boundaries so logical segment N always maps to the same media time.
		videoWillTranscode = true
	}
	_, subtitleRenditionWanted := selectedTextSubtitleStream(tr.subtitleStreams, tr.session.SubtitleTrackIndex)
	subtitleRenditionWanted = tr.session.PlaybackTarget == "web" && subtitleRenditionWanted
	tr.forceVideoTranscodeForWebSubtitleSeek = shouldForceWebSubtitleVideoTranscode(tr.session.PlaybackTarget, tr.subtitleStreams, tr.session.SubtitleTrackIndex, tr.session.TranscodingOffset) && !tr.session.NoVideoEncode
	if tr.forceVideoTranscodeForWebSubtitleSeek {
		videoWillTranscode = true
	}

	// Build the video encode plan up-front so any hardware-device
	// initialization (-vaapi_device / -init_hw_device) can be injected as a
	// global option BEFORE -i. The plan picks a GPU H.264 encoder when one is
	// detected and working, and tone maps HDR/DV down to SDR for web and Cast.

	tr.useWebEncodePlan = videoWillTranscode && (tr.session.PlaybackTarget == "web" || tr.stableCastMode)
	tr.burn = burnPlan{}
	if tr.useWebEncodePlan {
		tr.session.mu.RLock()
		forceSoftwareEncode := tr.session.forceSoftwareEncode
		tr.session.mu.RUnlock()
		caps := tr.m.hwAccelCaps()
		if forceSoftwareEncode {
			caps = detectHWAccel(tr.m.ffmpegPath, string(HWNone))
		}
		tonemapNeeded := tr.session.HasDV || tr.session.HasHDR
		castMaxWidth, castMaxHeight, castMaxFPS := 0, 0, 0
		if tr.stableCastMode {
			tr.session.mu.RLock()
			capHeight := tr.session.CastMaxHeight
			tr.session.mu.RUnlock()
			castMaxWidth, castMaxHeight, castMaxFPS = legacyCastEncodeLimits(tr.session.ProbeData, capHeight)
			log.Printf("[hls] session %s: compatibility Cast encode box %dx%d@%d (capHeight=%d)",
				tr.session.ID, castMaxWidth, castMaxHeight, castMaxFPS, capHeight)
		}
		sourceTransfer := ""
		if tr.session.ProbeData != nil {
			sourceTransfer = tr.session.ProbeData.ColorTransfer
		}
		// A client with a streaming limit (Jellyfin bridge) gets an encode
		// within it.
		maxVideoBitrate := tr.session.ClientCaps.maxVideoBitrate()
		castMaxWidth, castMaxHeight = fitBitrateBox(castMaxWidth, castMaxHeight, maxVideoBitrate)
		tr.burn = burnSubtitlePlan(tr.session.ProbeData, tr.session.ClientCaps, castMaxWidth, castMaxHeight)
		tr.webEncodePlan = buildVideoEncodePlanWithLimits(
			caps,
			tonemapNeeded,
			castMaxWidth,
			castMaxHeight,
			castMaxFPS,
			sourceTransfer,
		)
		tr.webEncodePlan.EncoderArgs = capEncoderBitrate(tr.webEncodePlan.EncoderArgs, maxVideoBitrate)
		if maxVideoBitrate > 0 {
			log.Printf("[hls] session %s: video bitrate capped at %d bit/s (box %dx%d)", tr.session.ID, maxVideoBitrate, castMaxWidth, castMaxHeight)
		}
		if len(tr.webEncodePlan.GlobalArgs) > 0 {
			tr.args = append(tr.args, tr.webEncodePlan.GlobalArgs...)
		}
		log.Printf("[hls] session %s: web encode plan kind=%s hwEncode=%v tonemapped=%v filter=%q",
			tr.session.ID, tr.webEncodePlan.Kind, tr.webEncodePlan.HardwareEncode, tr.webEncodePlan.Tonemapped, tr.webEncodePlan.Filter)
		tr.session.mu.Lock()
		tr.session.VideoEncoder = string(tr.webEncodePlan.Kind)
		if tr.webEncodePlan.Kind == HWNone {
			tr.session.VideoEncoder = "libx264"
		}
		tr.session.ToneMapper = tr.webEncodePlan.Tonemap
		tr.session.HardwareEncode = tr.webEncodePlan.HardwareEncode
		tr.session.mu.Unlock()
	}

	// Force INPUT seeking when muxing a same-pass subtitle so the single -ss before -i applies to
	// BOTH the video and the subtitle output. OUTPUT seeking only seeks the first output, which
	// would leave the subtitle starting at the beginning of the file and wildly out of sync.
	useOutputSeeking := tr.session.TranscodingOffset > 0 &&
		tr.session.TranscodingOffset < outputSeekThreshold &&
		!subtitleRenditionWanted &&
		!tr.stableCastMode &&
		!tr.stableCopyMode

	// A recovery of copied video goes on at a keyframe. An output seek would drop
	// everything up to the next one.
	atKeyframe := tr.resumesCopiedVideo(videoWillTranscode)
	useOutputSeeking = useOutputSeeking && !atKeyframe

	// For INPUT seeking, add -ss before -i.
	// -noaccurate_seek is only for pure video-copy: first packet must be a keyframe.
	// Whenever we decode (transcode, web mid-file PTS reset, same-pass subs, cast),
	// use accurate seek so A/V (and subs) share the requested content time — not the
	// prior keyframe for one stream and the request time for the other.
	if tr.session.TranscodingOffset > 0 && !useOutputSeeking {
		if tr.growingSkip >= 0 {
			// Read from the program tables before the segment's keyframe; the
			// file's start time is taken off explicitly (-start_at_zero would
			// take off this run's first timestamp), keeping the timeline.
			tr.args = append(tr.args, "-skip_initial_bytes", strconv.FormatInt(tr.growingSkip, 10),
				"-itsoffset", strconv.FormatFloat(-tr.growingStart, 'f', 6, 64))
			log.Printf("[hls] session %s: growing copy run starts at byte %d (segment %d, %.3fs)", tr.session.ID, tr.growingSkip, tr.session.SegmentStartNumber, tr.session.TranscodingOffset)
		} else if tr.stableCopyMode || atKeyframe {
			// The offset is a keyframe. FFmpeg pulls keyframe seeks back
			// (by ~0.13s for video with B-frames, plus the container start time),
			// so aim just past the keyframe to land exactly on it.
			seekTarget := tr.session.TranscodingOffset + stableCopySeekLead
			if tr.session.isMPEGTS() {
				seekTarget = math.Max(tr.session.TranscodingOffset-stableCopyTSSeekBack, 0)
			}
			tr.args = append(tr.args, "-noaccurate_seek", "-ss", fmt.Sprintf("%.3f", seekTarget))
			log.Printf("[hls] session %s: copy INPUT seek to keyframe %.3fs (target %.3fs)", tr.session.ID, tr.session.TranscodingOffset, seekTarget)
		} else if !tr.session.NoVideoEncode && useAccurateHLSInputSeek(tr.session.PlaybackTarget, tr.session.TranscodingOffset, videoWillTranscode, subtitleRenditionWanted, tr.stableCastMode) {
			tr.args = append(tr.args, "-ss", fmt.Sprintf("%.3f", tr.session.TranscodingOffset))
			log.Printf("[hls] session %s: using accurate INPUT seeking to %.3fs", tr.session.ID, tr.session.TranscodingOffset)
		} else {
			tr.args = append(tr.args, "-noaccurate_seek", "-ss", fmt.Sprintf("%.3f", tr.session.TranscodingOffset))
			log.Printf("[hls] session %s: using INPUT seeking to %.3fs with -noaccurate_seek", tr.session.ID, tr.session.TranscodingOffset)
		}
	}

	if tr.followInput {
		tr.args = append(tr.args, growingFollowInputArgs()...)
	}

	if tr.burn.canvas != "" {
		tr.args = append(tr.args, "-canvas_size", tr.burn.canvas) // the picture subtitle's
	}
	if caps := tr.session.ClientCaps; caps != nil && caps.BurnSubtitle > 0 && tr.burn.input == "" {
		why := "the video is not encoded"
		if tr.useWebEncodePlan {
			why = "it is no picture subtitle of the file"
		}
		log.Printf("[hls] session %s: subtitle %d not drawn into the video: %s", tr.session.ID, caps.BurnSubtitle, why)
	}

	// Add input source - use proxy URL or local direct path if available, otherwise use pipe.
	if tr.proxyURL != "" {
		tr.args = append(tr.args, "-i", tr.proxyURL)
		log.Printf("[hls] session %s: FFmpeg input set to proxy URL: %s", tr.session.ID, tr.proxyURL)
	} else if tr.directInputPath != "" {
		tr.args = append(tr.args, "-i", tr.directInputPath)
		log.Printf("[hls] session %s: FFmpeg input set to direct local path: %s", tr.session.ID, tr.directInputPath)
	} else {
		tr.args = append(tr.args, "-i", "pipe:0")
		log.Printf("[hls] session %s: FFmpeg input set to pipe:0", tr.session.ID)
	}

	// For OUTPUT seeking, add -ss after -i
	if useOutputSeeking {
		tr.args = append(tr.args, "-ss", fmt.Sprintf("%.3f", tr.session.TranscodingOffset))
		log.Printf("[hls] session %s: using OUTPUT seeking to %.3fs (reads from start)", tr.session.ID, tr.session.TranscodingOffset)
	}

	// If we're seeking and know the total duration, tell FFmpeg how much content to expect
	// This ensures the HLS playlist reports the correct remaining duration
	// Not for stable copy: with -copyts the output clock starts at the seek
	// point, and the run must reach the end of the title anyway.
	if tr.session.TranscodingOffset > 0 && tr.session.Duration > 0 && !tr.stableCopyMode {
		remainingDuration := tr.session.Duration - tr.session.TranscodingOffset
		if atKeyframe {
			remainingDuration += stableCopySeekLead // it may count from before the keyframe
		}
		if remainingDuration > 0 {
			tr.args = append(tr.args, "-t", fmt.Sprintf("%.3f", remainingDuration))
			log.Printf("[hls] session %s: limiting duration to remaining %.3fs (total=%.3fs, offset=%.3fs)",
				tr.session.ID, remainingDuration, tr.session.Duration, tr.session.TranscodingOffset)
		}
	}

	// Normalize all output stream timestamps to start at 0
	// This ensures A/V sync when transcoding TrueHD/DTS audio (which have variable timing)
	// and helps maintain subtitle sync across seek operations
	if tr.growingSkip < 0 {
		tr.args = append(tr.args, "-start_at_zero")
	}
	if tr.stableCopyMode {
		// Keep source timestamps: every run, wherever it starts, then shares one
		// timeline and the indexed keyframe times are the cut points.
		tr.args = append(tr.args, "-copyts", "-avoid_negative_ts", "disabled")
	}

	tr.session.mu.RLock()
	tr.castSegmentStartNumber = tr.session.SegmentStartNumber
	tr.session.mu.RUnlock()
	stableCastOffset := tr.stableCastMode && tr.castSegmentStartNumber > 0

	// Web mid-file starts also force per-stream PTS reset via filters (see below).
	// make_zero keeps the MPEG-TS muxer from emitting negative DTS that MSE rejects.
	// A stable Cast run must not use it: make_zero rebases the output and cancels
	// -output_ts_offset, so every restarted run would begin at PTS ~0 and the
	// player would buffer it at the wrong position. The offset (at least one
	// segment) already keeps DTS positive there.
	if !tr.stableCopyMode && webSeekTimelineResetNeeded(tr.session.PlaybackTarget, tr.session.TranscodingOffset) {
		if stableCastOffset {
			tr.args = append(tr.args, "-avoid_negative_ts", "disabled")
		} else {
			tr.args = append(tr.args, "-avoid_negative_ts", "make_zero")
		}
		log.Printf("[hls] session %s: web seek/resume timeline reset enabled (setpts/asetpts)", tr.session.ID)
	}

	if stableCastOffset {
		// FFmpeg rebases a seeked run to zero. Offset its output timestamps back
		// into the receiver's stable HLS timeline.
		tr.args = append(tr.args, "-output_ts_offset", fmt.Sprintf("%.3f", float64(tr.castSegmentStartNumber)*hlsSegmentDuration))
	}

	if tr.burn.input != "" {
		tr.args = append(tr.args, "-map", "[vburned]") // drawn with the video arguments
	} else {
		tr.args = append(tr.args,
			"-map", tr.session.ProbeData.videoMapSpec(), // Map primary video stream
		)
	}

	// Audio track selection
	tr.mappedSpecificAudio = false
	if tr.session.AudioTrackIndex >= 0 {
		// Find the requested audio stream in our probed list
		var selectedStream *audioStreamInfo
		for i := range tr.audioStreams {
			if tr.audioStreams[i].Index == tr.session.AudioTrackIndex {
				selectedStream = &tr.audioStreams[i]
				break
			}
		}

		if selectedStream != nil {
			// Check if this is an incompatible audio codec (TrueHD, DTS, etc.)
			needsTranscode := IsIncompatibleAudioCodec(selectedStream.Codec) && !tr.session.audioTranscodingDisabled()

			if needsTranscode {
				// Incompatible codec selected - we need to transcode it
				log.Printf("[hls] session %s: requested audio track %d is %s (incompatible); will transcode to AAC", tr.session.ID, tr.session.AudioTrackIndex, selectedStream.Codec)
				// Map by absolute stream index and transcode
				audioMap := fmt.Sprintf("0:%d", selectedStream.Index)
				tr.args = append(tr.args, "-map", audioMap)
				tr.mappedSpecificAudio = true
			} else {
				// Compatible codec selected - map it directly by absolute stream index
				// This avoids issues with TrueHD filtering affecting relative indices
				audioMap := fmt.Sprintf("0:%d", selectedStream.Index)
				tr.args = append(tr.args, "-map", audioMap)
				tr.mappedSpecificAudio = true
				log.Printf("[hls] session %s: mapping specific audio stream (streamIndex=%d codec=%s)",
					tr.session.ID, selectedStream.Index, selectedStream.Codec)
			}
		} else if len(tr.audioStreams) > 0 {
			log.Printf("[hls] session %s: requested audio stream index %d not found among %d audio streams; defaulting to automatic mapping",
				tr.session.ID, tr.session.AudioTrackIndex, len(tr.audioStreams))
		} else {
			log.Printf("[hls] session %s: audio stream metadata unavailable for requested index %d; defaulting to automatic mapping",
				tr.session.ID, tr.session.AudioTrackIndex)
		}
	}

	if !tr.mappedSpecificAudio {
		// When no specific audio track is selected, default to the first audio stream
		// This ensures consistent behavior with the frontend's expectations and avoids
		// the Expo Video player defaulting to the first track in a multi-track manifest
		if tr.hasTrueHD && tr.hasCompatibleAudio {
			// The first compatible audio stream (excluding TrueHD, commentary last)
			log.Printf("[hls] session %s: no specific audio track selected, defaulting to first compatible stream", tr.session.ID)
			if stream, ok := defaultAudioStream(tr.audioStreams, tr.hasTrueHD, tr.hasCompatibleAudio); ok {
				tr.args = append(tr.args, "-map", fmt.Sprintf("0:%d", stream.Index))
				log.Printf("[hls] session %s: mapped first compatible audio stream %d (codec=%s)",
					tr.session.ID, stream.Index, stream.Codec)
			}
		} else {
			// Map only the first audio stream
			tr.args = append(tr.args, "-map", "0:a:0")
			log.Printf("[hls] session %s: no specific audio track selected, mapped first audio stream", tr.session.ID)
		}
	}

	// Same-pass WebVTT subtitle rendition (web player only).
	// The selected text subtitle is muxed in THIS ffmpeg pass (sharing accurate -ss,
	// start_at_zero, and make_zero with video/audio) and exposed as a single synced
	// WebVTT file (second -f webvtt output below). Independent setpts/asetpts are
	// disabled in this mode so WebVTT cues stay on the same demuxer clock as A/V;
	// the web overlay renders with a zero offset. Gated to PlaybackTarget=="web".
	tr.webSubtitleRendition = false
	tr.webSubtitleAbsIndex = -1
}
