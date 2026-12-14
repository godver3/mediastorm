package handlers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"novastream/services/castcaps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"novastream/services/streaming"
)

// startTranscoding begins FFmpeg HLS transcoding
func (m *HLSManager) startTranscoding(ctx context.Context, session *HLSSession, forceAAC bool) error {
	startTime := time.Now()
	session.disableUnsafeDirectCast(m.castCapabilities(session))
	stableCastMode := session.usesStableCastTimeline()
	stableCopyMode := session.usesStableCopyTimeline()
	if stableCastMode {
		// Legacy Cast output must not depend on receiver/TV Dolby passthrough support.
		forceAAC = true
	}

	// Cache forceAAC for recovery restarts
	session.mu.Lock()
	if session.Stopped {
		session.mu.Unlock()
		log.Printf("[hls] session %s: transcoding start skipped because the session was stopped", session.ID)
		return nil
	}
	session.forceAAC = forceAAC
	session.mu.Unlock()

	log.Printf("[hls] session %s: starting transcoding pipeline", session.ID)
	log.Printf("[hls] session %s: initial memory stats - goroutines=%d", session.ID, runtime.NumGoroutine())

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	log.Printf("[hls] session %s: memory - alloc=%d MB, sys=%d MB, numGC=%d",
		session.ID, memStats.Alloc/1024/1024, memStats.Sys/1024/1024, memStats.NumGC)

	if session.TranscodingOffset > 0 {
		log.Printf("[hls] session %s: applying transcoding offset %.3fs", session.ID, session.TranscodingOffset)
	}

	// Use cached probe data from CreateSession if available, otherwise probe now (recovery case)
	var audioStreams []audioStreamInfo
	var subtitleStreams []subtitleStreamInfo
	var hasTrueHD, hasCompatibleAudio bool

	if session.ProbeData != nil {
		// Use cached unified probe results - no additional ffprobe calls needed
		audioStreams = session.ProbeData.AudioStreams
		subtitleStreams = session.ProbeData.SubtitleStreams
		hasTrueHD = session.ProbeData.HasTrueHD
		hasCompatibleAudio = session.ProbeData.HasCompatibleAudio
		log.Printf("[hls] session %s: using cached probe data (audioStreams=%d, subStreams=%d, hasTrueHD=%v, hasCompatibleAudio=%v)",
			session.ID, len(audioStreams), len(subtitleStreams), hasTrueHD, hasCompatibleAudio)
	} else {
		// Fallback: probe now (for recovery restarts or if unified probe failed)
		log.Printf("[hls] session %s: no cached probe data, probing now", session.ID)
		audioStreams, hasTrueHD, hasCompatibleAudio, _ = m.probeAudioStreams(ctx, session.Path)
		if session.SubtitleTrackIndex >= 0 {
			if streams, err := m.probeSubtitleStreams(ctx, session.Path); err == nil {
				subtitleStreams = streams
			} else {
				log.Printf("[hls] session %s: subtitle probe failed: %v", session.ID, err)
			}
		}
	}

	if hasTrueHD {
		log.Printf("[hls] session %s: TrueHD audio detected, will handle appropriately", session.ID)
		if !hasCompatibleAudio {
			// Force AAC transcoding if no compatible audio found
			log.Printf("[hls] session %s: no compatible audio found, forcing AAC transcoding", session.ID)
			forceAAC = true
		}
	}

	// For fMP4 output (DV/HDR), if audio is not compatible with MP4 container (e.g., pcm_bluray),
	// force AAC transcoding to avoid "codec not currently supported in container" errors
	if !hasCompatibleAudio && (session.HasDV || session.HasHDR) {
		log.Printf("[hls] session %s: fMP4 output with incompatible audio codec, forcing AAC transcoding", session.ID)
		forceAAC = true
	}

	if len(audioStreams) == 0 && (session.HasDV || session.HasHDR) {
		log.Printf("[hls] session %s: audio probe returned no streams and fMP4 output required; forcing AAC transcoding for safety", session.ID)
		forceAAC = true
	}

	if session.audioTranscodingDisabled() && forceAAC {
		// Audio transcoding disabled (server-wide or Jellyfin bridge): copied whatever it is,
		// unless no segment container can hold it.
		if selected, ok := mappedAudioStream(audioStreams, session.AudioTrackIndex, hasTrueHD, hasCompatibleAudio); ok && audioUnfitForSegments(selected.Codec) {
			log.Printf("[hls] session %s: audio transcoding disabled, but %s cannot be stored in HLS segments; converting it to AAC", session.ID, selected.Codec)
		} else {
			log.Printf("[hls] session %s: audio transcoding disabled; copying audio instead of converting it to AAC", session.ID)
			forceAAC = false
		}
	}

	if session.DirectCastMode && !forceAAC && directCastAudioNeedsAAC(audioStreams, session.AudioTrackIndex) {
		caps := m.castCapabilities(session)
		if caps.Supports(castcaps.VariantTSAC3) && isSelectedAudioDolby(audioStreams, session.AudioTrackIndex) {
			log.Printf("[hls] session %s: receiver supports AC-3; copying Dolby audio in direct Cast mode", session.ID)
		} else {
			log.Printf("[hls] session %s: direct Cast audio is not AAC; re-encoding audio only so the receiver can decode it (video stays copied)", session.ID)
			forceAAC = true
			session.mu.Lock()
			session.forceAAC = true
			session.mu.Unlock()
		}
	}

	if stableCopyMode && !forceAAC {
		// Browsers decode AAC (and MP3) natively but not AC-3/E-AC-3/DTS in
		// MSE; only the audio is converted, the video stays copied. Clients
		// that declared more HLS audio codecs keep those as they are. AAC
		// with more than two channels (or an unknown count) is converted to
		// stereo for a browser too: MSE plays multichannel AAC unreliably.
		if selected, ok := mappedAudioStream(audioStreams, session.AudioTrackIndex, hasTrueHD, hasCompatibleAudio); !ok || stableCopyAudioNeedsAAC(selected, session) {
			forceAAC = true
			session.mu.Lock()
			session.forceAAC = true
			session.mu.Unlock()
		}
	}

	// For seeking to work with -c:v copy, we need a seekable input
	// Check if we can get a direct HTTP URL instead of using a pipe
	log.Printf("[hls] session %s: checking for direct URL support (transcodingOffset=%.3f)", session.ID, session.TranscodingOffset)
	directURL, hasDirectURL := m.getDirectURL(ctx, session)
	if hasDirectURL {
		videoTracef("[hls] session %s: got direct URL", session.ID)
	} else {
		log.Printf("[hls] session %s: no direct URL available, using pipe", session.ID)
	}

	var resp *streaming.Response
	var usingPipe bool
	var headerPrefix []byte
	var requireMatroskaAlign bool
	var proxyURL string // URL for FFmpeg to use (via throttling proxy)
	var directInputPath string

	var proxy *throttlingProxy // proxy server to close when done

	// For remote direct URLs, use a throttling proxy so FFmpeg can use HTTP Range requests for
	// seeking while we still control the download speed. Local providers return filesystem paths;
	// pass those straight to FFmpeg instead of treating them as HTTP URLs.
	if hasDirectURL {
		if isHTTPDirectURL(directURL) {
			videoTracef("[hls] session %s: setting up throttling proxy for direct URL", session.ID)

			var err error
			proxy, proxyURL, err = newThrottlingProxy(directURL, session, m.applyExternalUsenetWebDAVAuth, m.sourceMonitor(session))
			if err != nil {
				log.Printf("[hls] session %s: failed to create throttling proxy: %v, falling back to pipe", session.ID, err)
				hasDirectURL = false // Fall through to pipe handling
			} else {
				log.Printf("[hls] session %s: throttling proxy ready at %s", session.ID, proxyURL)
			}
		} else {
			directInputPath = strings.TrimSpace(directURL)
			log.Printf("[hls] session %s: FFmpeg will read direct local input: %s", session.ID, directInputPath)
		}
	}

	// Watch-while-recording: follow the local file while the recording runs.
	session.mu.RLock()
	growingSource := session.GrowingSource
	session.mu.RUnlock()
	followInput := false
	if growingSource {
		followInput = shouldFollowGrowingInput(growingSource, directInputPath, m.sourceIsGrowing(ctx, session.Path))
		session.mu.Lock()
		session.SourceGrowing = followInput
		session.mu.Unlock()
		log.Printf("[hls] session %s: growing source follow=%v (local input=%v)", session.ID, followInput, directInputPath != "")
	}
	// A growing copy timeline restarted further in begins reading at the
	// segment's place in the file: a seek searches up to the end of the file,
	// where a following input waits for more data on every probe
	// (hls_growing_copy.go). Without a known place the run does not follow.
	growingSkip, growingStart := int64(-1), 0.0
	if followInput && stableCopyMode && session.TranscodingOffset > 0 {
		if skip, start, ok := m.growingRestartOffset(ctx, session); ok {
			growingSkip, growingStart = skip, start
		} else {
			followInput = false
			session.mu.Lock()
			session.SourceGrowing = false
			session.mu.Unlock()
			log.Printf("[hls] session %s: no file offset for segment %d; this run does not follow the file", session.ID, session.SegmentStartNumber)
		}
	}

	var pipeOffset int64 // where the pipe input starts in the file
	if !hasDirectURL {
		// Fall back to pipe streaming only if direct URL not available
		providerStartTime := time.Now()
		log.Printf("[hls] session %s: requesting stream from provider", session.ID)

		// Calculate byte offset from time offset for seeking support
		var rangeHeader string
		if session.TranscodingOffset > 0 && session.Duration > 0 {
			// Get file size for byte offset calculation
			headResp, err := m.streamer.Stream(ctx, streaming.Request{
				Path:   session.Path,
				Method: http.MethodHead,
			})
			if err == nil && headResp != nil {
				fileSize := headResp.ContentLength
				headResp.Close()

				if fileSize > 0 {
					// Calculate approximate byte offset: (fileSize / duration) * transcodingOffset
					byteOffset := int64(float64(fileSize) / session.Duration * session.TranscodingOffset)

					if byteOffset > 0 && supportsPipeRange(session.Path) {
						if isMatroskaPath(session.Path) {
							if byteOffset <= matroskaHeaderPrefixBytes {
								log.Printf("[hls] session %s: matroska offset %d too small for ranged pipe; streaming from start", session.ID, byteOffset)
								byteOffset = 0
								headerPrefix = nil
								requireMatroskaAlign = false
							} else {
								headerLen := matroskaHeaderPrefixBytes
								if headerLen > byteOffset {
									headerLen = byteOffset
								}

								if prefix, err := m.fetchHeaderPrefix(ctx, session.Path, headerLen); err != nil {
									log.Printf("[hls] session %s: failed to fetch matroska header prefix: %v (falling back to full stream)", session.ID, err)
									byteOffset = 0
									headerPrefix = nil
									requireMatroskaAlign = false
								} else if len(prefix) == 0 {
									log.Printf("[hls] session %s: matroska header prefix empty, disabling ranged pipe", session.ID)
									byteOffset = 0
									headerPrefix = nil
									requireMatroskaAlign = false
								} else {
									headerPrefix = prefix
									requireMatroskaAlign = true
									log.Printf("[hls] session %s: prefetched %d bytes of matroska header for ranged seek", session.ID, len(prefix))

									if byteOffset > matroskaSeekBackoffBytes {
										byteOffset -= matroskaSeekBackoffBytes
										log.Printf("[hls] session %s: backing off %d bytes to help align matroska cluster (transcodingOffset=%.3fs)",
											session.ID, matroskaSeekBackoffBytes, session.TranscodingOffset)
									} else {
										log.Printf("[hls] session %s: matroska offset %d smaller than backoff; streaming from start", session.ID, byteOffset)
										byteOffset = 0
										headerPrefix = nil
										requireMatroskaAlign = false
									}
								}
							}
						}

						if byteOffset > 0 {
							rangeHeader = fmt.Sprintf("bytes=%d-", byteOffset)
							pipeOffset = byteOffset
							log.Printf("[hls] session %s: seeking pipe input from byte %d (time %.3fs, fileSize %d, duration %.3fs)",
								session.ID, byteOffset, session.TranscodingOffset, fileSize, session.Duration)
						}
					} else if byteOffset > 0 {
						log.Printf("[hls] session %s: container %q does not support ranged pipe seeks; streaming from start", session.ID, filepath.Ext(session.Path))
					}
				}
			}
		}

		streamResp, err := m.streamer.Stream(ctx, streaming.Request{
			Path:        session.Path,
			Method:      http.MethodGet,
			RangeHeader: rangeHeader,
		})
		if err != nil {
			log.Printf("[hls] session %s: provider stream failed after %v: %v",
				session.ID, time.Since(providerStartTime), err)
			m.sourceMonitor(session).readFailed(err)
			return fmt.Errorf("provider stream: %w", err)
		}
		resp = streamResp
		defer resp.Close()
		usingPipe = true

		log.Printf("[hls] session %s: provider stream established in %v", session.ID, time.Since(providerStartTime))
	}

	playlistPath := filepath.Join(session.OutputDir, "stream.m3u8")
	segmentPattern := filepath.Join(session.OutputDir, "segment%d.ts")

	// Reduce probe/analyze time for faster startup (default is 5MB/5s). A
	// local file (recordings) is cheap to read further, and an IPTV recording
	// can open with several seconds of audio from many tracks before the first
	// video packet: within 1MB FFmpeg never learns the video's size and the
	// muxer refuses to start ("dimensions not set"). Probing stops as soon as
	// every stream is known, so ordinary files start as fast as before.
	// Only recordings: other local inputs can be library files on NFS/SMB,
	// where a late stream (sparse subtitles) would make FFmpeg read far ahead.
	probeSize, analyzeDuration := "1000000", "500000" // 1MB, 0.5s
	if directInputPath != "" && !isHTTPDirectURL(directInputPath) && isRecordingSessionPath(session) {
		probeSize, analyzeDuration = "50000000", "20000000" // 50MB, 20s
	}

	// Build FFmpeg args for HLS output with Dolby Vision support
	args := []string{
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
	videoWillTranscode := hlsWebVideoWillTranscode(session.PlaybackTarget, session.ProbeData) && !stableCopyMode && !session.NoVideoEncode
	if stableCastMode {
		// Stable Cast timelines require deterministic two-second keyframe
		// boundaries so logical segment N always maps to the same media time.
		videoWillTranscode = true
	}
	_, subtitleRenditionWanted := selectedTextSubtitleStream(subtitleStreams, session.SubtitleTrackIndex)
	subtitleRenditionWanted = session.PlaybackTarget == "web" && subtitleRenditionWanted
	forceVideoTranscodeForWebSubtitleSeek := shouldForceWebSubtitleVideoTranscode(session.PlaybackTarget, subtitleStreams, session.SubtitleTrackIndex, session.TranscodingOffset) && !session.NoVideoEncode
	if forceVideoTranscodeForWebSubtitleSeek {
		videoWillTranscode = true
	}

	// Build the video encode plan up-front so any hardware-device
	// initialization (-vaapi_device / -init_hw_device) can be injected as a
	// global option BEFORE -i. The plan picks a GPU H.264 encoder when one is
	// detected and working, and tone maps HDR/DV down to SDR for web and Cast.
	var webEncodePlan videoEncodePlan
	useWebEncodePlan := videoWillTranscode && (session.PlaybackTarget == "web" || stableCastMode)
	if useWebEncodePlan {
		session.mu.RLock()
		forceSoftwareEncode := session.forceSoftwareEncode
		session.mu.RUnlock()
		caps := m.hwAccelCaps()
		if forceSoftwareEncode {
			caps = detectHWAccel(m.ffmpegPath, string(HWNone))
		}
		tonemapNeeded := session.HasDV || session.HasHDR
		castMaxWidth, castMaxHeight, castMaxFPS := 0, 0, 0
		if stableCastMode {
			session.mu.RLock()
			capHeight := session.CastMaxHeight
			session.mu.RUnlock()
			castMaxWidth, castMaxHeight, castMaxFPS = legacyCastEncodeLimits(session.ProbeData, capHeight)
			log.Printf("[hls] session %s: compatibility Cast encode box %dx%d@%d (capHeight=%d)",
				session.ID, castMaxWidth, castMaxHeight, castMaxFPS, capHeight)
		}
		sourceTransfer := ""
		if session.ProbeData != nil {
			sourceTransfer = session.ProbeData.ColorTransfer
		}
		webEncodePlan = buildVideoEncodePlanWithLimits(
			caps,
			tonemapNeeded,
			castMaxWidth,
			castMaxHeight,
			castMaxFPS,
			sourceTransfer,
		)
		if len(webEncodePlan.GlobalArgs) > 0 {
			args = append(args, webEncodePlan.GlobalArgs...)
		}
		log.Printf("[hls] session %s: web encode plan kind=%s hwEncode=%v tonemapped=%v filter=%q",
			session.ID, webEncodePlan.Kind, webEncodePlan.HardwareEncode, webEncodePlan.Tonemapped, webEncodePlan.Filter)
		session.mu.Lock()
		session.VideoEncoder = string(webEncodePlan.Kind)
		if webEncodePlan.Kind == HWNone {
			session.VideoEncoder = "libx264"
		}
		session.ToneMapper = webEncodePlan.Tonemap
		session.HardwareEncode = webEncodePlan.HardwareEncode
		session.mu.Unlock()
	}

	// Force INPUT seeking when muxing a same-pass subtitle so the single -ss before -i applies to
	// BOTH the video and the subtitle output. OUTPUT seeking only seeks the first output, which
	// would leave the subtitle starting at the beginning of the file and wildly out of sync.
	useOutputSeeking := session.TranscodingOffset > 0 &&
		session.TranscodingOffset < outputSeekThreshold &&
		!subtitleRenditionWanted &&
		!stableCastMode &&
		!stableCopyMode

	// For INPUT seeking, add -ss before -i.
	// -noaccurate_seek is only for pure video-copy: first packet must be a keyframe.
	// Whenever we decode (transcode, web mid-file PTS reset, same-pass subs, cast),
	// use accurate seek so A/V (and subs) share the requested content time — not the
	// prior keyframe for one stream and the request time for the other.
	if session.TranscodingOffset > 0 && !useOutputSeeking {
		if growingSkip >= 0 {
			// Read from the program tables before the segment's keyframe; the
			// file's start time is taken off explicitly (-start_at_zero would
			// take off this run's first timestamp), keeping the timeline.
			args = append(args, "-skip_initial_bytes", strconv.FormatInt(growingSkip, 10),
				"-itsoffset", strconv.FormatFloat(-growingStart, 'f', 6, 64))
			log.Printf("[hls] session %s: growing copy run starts at byte %d (segment %d, %.3fs)", session.ID, growingSkip, session.SegmentStartNumber, session.TranscodingOffset)
		} else if stableCopyMode {
			// The offset is an indexed keyframe. FFmpeg pulls keyframe seeks back
			// (by ~0.13s for video with B-frames, plus the container start time),
			// so aim just past the keyframe to land exactly on it.
			seekTarget := session.TranscodingOffset + stableCopySeekLead
			if session.ProbeData != nil && session.ProbeData.MPEGTS || session.ProbeData == nil && (isMPEGTSPath(session.Path) || isMPEGTSPath(session.OriginalPath)) {
				seekTarget = math.Max(session.TranscodingOffset-stableCopyTSSeekBack, 0)
			}
			args = append(args, "-noaccurate_seek", "-ss", fmt.Sprintf("%.3f", seekTarget))
			log.Printf("[hls] session %s: stable copy INPUT seek to keyframe %.3fs (target %.3fs)", session.ID, session.TranscodingOffset, seekTarget)
		} else if !session.NoVideoEncode && useAccurateHLSInputSeek(session.PlaybackTarget, session.TranscodingOffset, videoWillTranscode, subtitleRenditionWanted, stableCastMode) {
			args = append(args, "-ss", fmt.Sprintf("%.3f", session.TranscodingOffset))
			log.Printf("[hls] session %s: using accurate INPUT seeking to %.3fs", session.ID, session.TranscodingOffset)
		} else {
			args = append(args, "-noaccurate_seek", "-ss", fmt.Sprintf("%.3f", session.TranscodingOffset))
			log.Printf("[hls] session %s: using INPUT seeking to %.3fs with -noaccurate_seek", session.ID, session.TranscodingOffset)
		}
	}

	if followInput {
		args = append(args, growingFollowInputArgs()...)
	}

	// Add input source - use proxy URL or local direct path if available, otherwise use pipe.
	if proxyURL != "" {
		args = append(args, "-i", proxyURL)
		log.Printf("[hls] session %s: FFmpeg input set to proxy URL: %s", session.ID, proxyURL)
	} else if directInputPath != "" {
		args = append(args, "-i", directInputPath)
		log.Printf("[hls] session %s: FFmpeg input set to direct local path: %s", session.ID, directInputPath)
	} else {
		args = append(args, "-i", "pipe:0")
		log.Printf("[hls] session %s: FFmpeg input set to pipe:0", session.ID)
	}

	// For OUTPUT seeking, add -ss after -i
	if useOutputSeeking {
		args = append(args, "-ss", fmt.Sprintf("%.3f", session.TranscodingOffset))
		log.Printf("[hls] session %s: using OUTPUT seeking to %.3fs (reads from start)", session.ID, session.TranscodingOffset)
	}

	// If we're seeking and know the total duration, tell FFmpeg how much content to expect
	// This ensures the HLS playlist reports the correct remaining duration
	// Not for stable copy: with -copyts the output clock starts at the seek
	// point, and the run must reach the end of the title anyway.
	if session.TranscodingOffset > 0 && session.Duration > 0 && !stableCopyMode {
		remainingDuration := session.Duration - session.TranscodingOffset
		if remainingDuration > 0 {
			args = append(args, "-t", fmt.Sprintf("%.3f", remainingDuration))
			log.Printf("[hls] session %s: limiting duration to remaining %.3fs (total=%.3fs, offset=%.3fs)",
				session.ID, remainingDuration, session.Duration, session.TranscodingOffset)
		}
	}

	// Normalize all output stream timestamps to start at 0
	// This ensures A/V sync when transcoding TrueHD/DTS audio (which have variable timing)
	// and helps maintain subtitle sync across seek operations
	if growingSkip < 0 {
		args = append(args, "-start_at_zero")
	}
	if stableCopyMode {
		// Keep source timestamps: every run, wherever it starts, then shares one
		// timeline and the indexed keyframe times are the cut points.
		args = append(args, "-copyts", "-avoid_negative_ts", "disabled")
	}

	session.mu.RLock()
	castSegmentStartNumber := session.SegmentStartNumber
	session.mu.RUnlock()
	stableCastOffset := stableCastMode && castSegmentStartNumber > 0

	// Web mid-file starts also force per-stream PTS reset via filters (see below).
	// make_zero keeps the MPEG-TS muxer from emitting negative DTS that MSE rejects.
	// A stable Cast run must not use it: make_zero rebases the output and cancels
	// -output_ts_offset, so every restarted run would begin at PTS ~0 and the
	// player would buffer it at the wrong position. The offset (at least one
	// segment) already keeps DTS positive there.
	if !stableCopyMode && webSeekTimelineResetNeeded(session.PlaybackTarget, session.TranscodingOffset) {
		if stableCastOffset {
			args = append(args, "-avoid_negative_ts", "disabled")
		} else {
			args = append(args, "-avoid_negative_ts", "make_zero")
		}
		log.Printf("[hls] session %s: web seek/resume timeline reset enabled (setpts/asetpts)", session.ID)
	}

	if stableCastOffset {
		// FFmpeg rebases a seeked run to zero. Offset its output timestamps back
		// into the receiver's stable HLS timeline.
		args = append(args, "-output_ts_offset", fmt.Sprintf("%.3f", float64(castSegmentStartNumber)*hlsSegmentDuration))
	}

	args = append(args,
		"-map", session.ProbeData.videoMapSpec(), // Map primary video stream
	)

	// Audio track selection
	mappedSpecificAudio := false
	if session.AudioTrackIndex >= 0 {
		// Find the requested audio stream in our probed list
		var selectedStream *audioStreamInfo
		for i := range audioStreams {
			if audioStreams[i].Index == session.AudioTrackIndex {
				selectedStream = &audioStreams[i]
				break
			}
		}

		if selectedStream != nil {
			// Check if this is an incompatible audio codec (TrueHD, DTS, etc.)
			needsTranscode := IsIncompatibleAudioCodec(selectedStream.Codec) && !session.audioTranscodingDisabled()

			if needsTranscode {
				// Incompatible codec selected - we need to transcode it
				log.Printf("[hls] session %s: requested audio track %d is %s (incompatible); will transcode to AAC", session.ID, session.AudioTrackIndex, selectedStream.Codec)
				// Map by absolute stream index and transcode
				audioMap := fmt.Sprintf("0:%d", selectedStream.Index)
				args = append(args, "-map", audioMap)
				mappedSpecificAudio = true
			} else {
				// Compatible codec selected - map it directly by absolute stream index
				// This avoids issues with TrueHD filtering affecting relative indices
				audioMap := fmt.Sprintf("0:%d", selectedStream.Index)
				args = append(args, "-map", audioMap)
				mappedSpecificAudio = true
				log.Printf("[hls] session %s: mapping specific audio stream (streamIndex=%d codec=%s)",
					session.ID, selectedStream.Index, selectedStream.Codec)
			}
		} else if len(audioStreams) > 0 {
			log.Printf("[hls] session %s: requested audio stream index %d not found among %d audio streams; defaulting to automatic mapping",
				session.ID, session.AudioTrackIndex, len(audioStreams))
		} else {
			log.Printf("[hls] session %s: audio stream metadata unavailable for requested index %d; defaulting to automatic mapping",
				session.ID, session.AudioTrackIndex)
		}
	}

	if !mappedSpecificAudio {
		// When no specific audio track is selected, default to the first audio stream
		// This ensures consistent behavior with the frontend's expectations and avoids
		// the Expo Video player defaulting to the first track in a multi-track manifest
		if hasTrueHD && hasCompatibleAudio {
			// The first compatible audio stream (excluding TrueHD, commentary last)
			log.Printf("[hls] session %s: no specific audio track selected, defaulting to first compatible stream", session.ID)
			if stream, ok := defaultAudioStream(audioStreams, hasTrueHD, hasCompatibleAudio); ok {
				args = append(args, "-map", fmt.Sprintf("0:%d", stream.Index))
				log.Printf("[hls] session %s: mapped first compatible audio stream %d (codec=%s)",
					session.ID, stream.Index, stream.Codec)
			}
		} else {
			// Map only the first audio stream
			args = append(args, "-map", "0:a:0")
			log.Printf("[hls] session %s: no specific audio track selected, mapped first audio stream", session.ID)
		}
	}

	// Same-pass WebVTT subtitle rendition (web player only).
	// The selected text subtitle is muxed in THIS ffmpeg pass (sharing accurate -ss,
	// start_at_zero, and make_zero with video/audio) and exposed as a single synced
	// WebVTT file (second -f webvtt output below). Independent setpts/asetpts are
	// disabled in this mode so WebVTT cues stay on the same demuxer clock as A/V;
	// the web overlay renders with a zero offset. Gated to PlaybackTarget=="web".
	webSubtitleRendition := false
	webSubtitleAbsIndex := -1
	if session.PlaybackTarget == "web" && session.SubtitleTrackIndex >= 0 && !stableCopyMode {
		if stream, ok := selectedTextSubtitleStream(subtitleStreams, session.SubtitleTrackIndex); ok {
			webSubtitleRendition = true
			webSubtitleAbsIndex = stream.Index
		}
	}
	if webSubtitleRendition {
		log.Printf("[hls] session %s: same-pass synced WebVTT subtitle enabled for stream %d", session.ID, webSubtitleAbsIndex)
	}
	session.mu.Lock()
	session.UsesSubtitleRendition = webSubtitleRendition
	session.mu.Unlock()

	// Independent setpts/asetpts only when there is no same-pass VTT sharing the demuxer clock.
	applyWebSeekPTSFilters := !stableCopyMode && !session.NoVideoEncode && webSeekPTSFiltersNeeded(session.PlaybackTarget, session.TranscodingOffset, webSubtitleRendition)
	if webSeekTimelineResetNeeded(session.PlaybackTarget, session.TranscodingOffset) && webSubtitleRendition {
		log.Printf("[hls] session %s: skipping setpts/asetpts so same-pass WebVTT stays on the shared demuxer timeline", session.ID)
	}

	// Check if video codec is compatible with iOS (H.264/HEVC only)
	// Legacy codecs like MPEG-4 Part 2 (XviD/DivX), MPEG-2, etc. need transcoding
	needsVideoTranscode := false
	videoCodec := ""
	if session.ProbeData != nil {
		videoCodec = session.ProbeData.VideoCodec
		// A stable copy session copies whatever its plan accepted (AV1 too).
		needsVideoTranscode = IsIncompatibleVideoCodec(videoCodec) && !stableCopyMode
	}
	if stableCastMode {
		needsVideoTranscode = true
		pixFmt, profile := "", ""
		if session.ProbeData != nil {
			pixFmt, profile = session.ProbeData.VideoPixFmt, session.ProbeData.VideoProfile
		}
		log.Printf("[hls] session %s: cast stable timeline requires deterministic H.264 segments; transcoding codec=%q pix_fmt=%q profile=%q",
			session.ID, videoCodec, pixFmt, profile)
	}
	// A stable copy session was planned for its client at creation; its video
	// is always copied.
	if session.PlaybackTarget == "web" && !isBrowserCopyCompatibleVideo(session.ProbeData) && !stableCopyMode {
		needsVideoTranscode = true
		if session.ProbeData != nil {
			log.Printf("[hls] session %s: web target requires browser-compatible video; transcoding codec=%q pix_fmt=%q profile=%q to H.264",
				session.ID, session.ProbeData.VideoCodec, session.ProbeData.VideoPixFmt, session.ProbeData.VideoProfile)
		} else {
			log.Printf("[hls] session %s: web target has no video probe data; transcoding to H.264", session.ID)
		}
	}
	if forceVideoTranscodeForWebSubtitleSeek {
		needsVideoTranscode = true
		log.Printf("[hls] session %s: web subtitle seek/resume requires video transcode for accurate subtitle sync", session.ID)
	}
	// setpts requires decode; force a web re-encode on mid-file starts even for copy-compatible
	// H.264 so we can reset the A/V clock after input -ss (skipped when same-pass VTT is active).
	if applyWebSeekPTSFilters && !needsVideoTranscode {
		needsVideoTranscode = true
		// Prefer software here: hardware device init must precede -i, and we are past that point.
		useWebEncodePlan = false
		log.Printf("[hls] session %s: web seek/resume forces video transcode for PTS reset", session.ID)
	}
	if needsVideoTranscode && session.NoVideoEncode {
		// Video transcoding is disabled server-wide: the video is copied whatever the player decodes.
		needsVideoTranscode = false
		log.Printf("[hls] session %s: video transcoding is disabled; copying codec=%q", session.ID, videoCodec)
	}

	if needsVideoTranscode {
		// Transcode video to H.264 when the source is incompatible or accurate web subtitle seeking
		// requires decoding away keyframe pre-roll.
		// Use ultrafast preset + zerolatency tune for fastest possible startup
		// Quality is slightly lower than veryfast but startup is significantly faster
		if useWebEncodePlan {
			// Web player path: GPU-accelerated H.264 encode (when available) plus
			// HDR/DV -> SDR tone mapping. webEncodePlan was built above so its
			// device-init globals could precede -i.
			vf := webEncodePlan.Filter
			if applyWebSeekPTSFilters {
				vf = withWebSeekVideoPTSReset(vf)
			}
			if vf != "" {
				args = append(args, "-vf", vf)
			}
			args = append(args, webEncodePlan.EncoderArgs...)
			args = append(args,
				"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%.3f)", hlsSegmentDuration),
				"-threads", "0", // Ignored by hardware encoders; used by libx264.
			)
			session.mu.Lock()
			session.TonemappedToSDR = webEncodePlan.Tonemapped
			session.mu.Unlock()
			log.Printf("[hls] session %s: transcoding to H.264 via %s (hwEncode=%v, tonemapped=%v)",
				session.ID, webEncodePlan.Kind, webEncodePlan.HardwareEncode, webEncodePlan.Tonemapped)
		} else {
			// Native/live transcode of an incompatible codec — CPU H.264, no tone mapping.
			// Also used for late web seek PTS-reset when a hardware plan was not prepared pre-input.
			if forceVideoTranscodeForWebSubtitleSeek {
				log.Printf("[hls] session %s: transcoding video codec %q to H.264 for accurate web subtitle seek/resume (ultrafast)", session.ID, videoCodec)
			} else {
				log.Printf("[hls] session %s: video transcode required for codec %q, transcoding to H.264 (ultrafast)", session.ID, videoCodec)
			}
			if applyWebSeekPTSFilters {
				args = append(args, "-vf", "setpts=PTS-STARTPTS,format=yuv420p")
			}
			args = append(args,
				"-c:v", "libx264",
				"-preset", "ultrafast",
				"-tune", "zerolatency",
				"-crf", "23",
				"-profile:v", "high",
				"-level", "4.1",
				"-pix_fmt", "yuv420p",
				"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%.3f)", hlsSegmentDuration),
				"-threads", "0", // Use all available CPU cores
			)
		}
		// When transcoding video for fMP4, also check if audio needs transcoding
		// MP3 audio doesn't work well in fMP4 containers on iOS - must use AAC
		if len(audioStreams) > 0 && audioStreams[0].Codec == "mp3" && !session.audioTranscodingDisabled() {
			log.Printf("[hls] session %s: MP3 audio detected with video transcode (fMP4), forcing AAC transcoding", session.ID)
			forceAAC = true
		}
	} else if stableCopyMode {
		session.mu.RLock()
		dvFailed, colorFailed := session.DVDisabled, session.HDRMetadataDisabled
		session.mu.RUnlock()
		args = append(args, session.CopyPlan.videoCopyArgs(dvFailed, colorFailed)...)

	} else {
		args = append(args,
			"-c:v", "copy", // Copy video codec (H.264/HEVC compatible)
		)
	}

	// For Dolby Vision and HDR10, we MUST use fMP4 segments (not MPEG-TS)
	// - DV: preserves Dolby Vision metadata
	// - HDR10: iOS AVPlayer can't properly decode HEVC in MPEG-TS segments
	var segmentExt string
	needsFmp4 := session.HasDV || session.HasHDR
	if stableCopyMode && session.CopyPlan.FMP4 {
		// Each segment is a self-contained fragmented MP4; ServeSegment hands
		// out one shared init.mp4 and the fragments (serveStableCopyFMP4).
		needsFmp4 = false
		segmentExt = ".mp4"
		log.Printf("[hls] session %s: stable copy timeline - video copied into fMP4 segments", session.ID)
	} else if stableCopyMode {
		needsFmp4 = false
		segmentExt = ".ts"
		log.Printf("[hls] session %s: stable copy timeline - video copied into MPEG-TS segments", session.ID)
	} else if stableCastMode {
		needsFmp4 = false
		segmentExt = ".ts"
		log.Printf("[hls] session %s: using MPEG-TS segments for cast compatibility", session.ID)
	} else if session.HasDV && !session.DVDisabled {
		segmentExt = ".m4s"
		if needsVideoTranscode || copiesOtherThanHEVC(session, needsVideoTranscode, videoCodec) {
			log.Printf("[hls] session %s: using fMP4 H.264 output for web-compatible Dolby Vision/HDR source; skipping HEVC DV tag and hevc_metadata filter", session.ID)
		} else {
			// Use correct codec tag based on DV profile:
			// - dvh1: Profile 8 with HDR10-compatible base layer (bl_compat_id=1,2)
			// - dvhe: Profile 5, 7 without HDR10-compatible base layer
			dvTag := "dvh1"
			if strings.HasPrefix(session.DVProfile, "dvhe.05") || strings.HasPrefix(session.DVProfile, "dvhe.07") {
				dvTag = "dvhe"
			}
			// For DV content, -strict unofficial enables FFmpeg to write dvcC/dvvC boxes
			// IMPORTANT: -strict unofficial MUST be placed AFTER -i (as output option, not input option)
			// NOTE: hevc_metadata filter is safe to use with DV - it only modifies VUI color parameters
			// and does NOT interfere with dvcC box generation (tested). This fixes sources with
			// incorrect color metadata (e.g., bt709 instead of bt2020/PQ) which cause saturated colors.
			// Do NOT use dovi_rpu filter as it DOES break dvcC generation.
			args = append(args, "-strict", "unofficial", "-tag:v", dvTag, "-bsf:v", "hevc_metadata=colour_primaries=9:transfer_characteristics=16:matrix_coefficients=9")
			log.Printf("[hls] session %s: using %s tag with fMP4 segments for Dolby Vision (profile: %s)", session.ID, dvTag, session.DVProfile)
		}
	} else if session.HasHDR || (session.HasDV && session.DVDisabled) {
		// Also handles DV fallback - DV Profile 8 has HDR10 base layer that plays fine without DV metadata
		segmentExt = ".m4s"
		if needsVideoTranscode || copiesOtherThanHEVC(session, needsVideoTranscode, videoCodec) {
			log.Printf("[hls] session %s: using fMP4 H.264 output for web-compatible HDR source; skipping hvc1 tag and hevc_metadata filter", session.ID)
		} else if session.HDRMetadataDisabled {
			// Use hevc_metadata to ensure proper BT.2020/PQ color signaling for HDR10 content.
			// Skip hevc_metadata filter if it failed previously (malformed SEI data)
			// Stream will still play, just without explicit HDR color signaling in fMP4
			args = append(args, "-tag:v", "hvc1")
			log.Printf("[hls] session %s: using hvc1 tag with fMP4 segments WITHOUT hevc_metadata filter (disabled due to malformed SEI)", session.ID)
		} else {
			args = append(args, "-tag:v", "hvc1", "-bsf:v", "hevc_metadata=colour_primaries=9:transfer_characteristics=16:matrix_coefficients=9")
			if session.DVDisabled {
				log.Printf("[hls] session %s: using hvc1 tag with fMP4 segments and HDR10 color metadata (DV disabled, using HDR10 base layer)", session.ID)
			} else {
				log.Printf("[hls] session %s: using hvc1 tag with fMP4 segments with HDR10 color metadata", session.ID)
			}
		}
	} else if session.CastMode && !needsVideoTranscode && castPrefersMpegTS(session, m.castCapabilities(session)) {
		// Cast receivers built into TVs (and older Chromecast firmware) reject
		// HLS in fMP4 outright: the load is accepted, segments are fetched, and
		// playback never starts. MPEG-TS is the universally understood Cast
		// container, and H.264 + AAC/AC-3 remux into it without re-encoding, so
		// direct Cast keeps its zero-transcode video path.
		needsFmp4 = false
		segmentExt = ".ts"
		log.Printf("[hls] session %s: using MPEG-TS segments for direct Cast remux (Chromecast fMP4 HLS is not universally supported)", session.ID)
	} else if forceAAC && !session.DirectCastMode {
		// Non-direct Cast sessions (forceAAC=true): use MPEG-TS for maximum
		// Chromecast compatibility. Direct Cast may still normalize audio to AAC
		// while preserving the original video/container path.
		needsFmp4 = false
		segmentExt = ".ts"
		log.Printf("[hls] session %s: using MPEG-TS segments for cast/forceAAC session (Chromecast compatibility)", session.ID)
	} else {
		// TESTING: Use fMP4 for all content (normally SDR uses .ts MPEG-TS segments)
		// This allows testing HLS with react-native-video for SDR content
		// Don't force codec tag - let FFmpeg auto-detect (works for both H.264 and HEVC)
		needsFmp4 = true
		segmentExt = ".m4s"
		log.Printf("[hls] session %s: using fMP4 segments for SDR content (testing, no codec tag forced)", session.ID)
	}

	// Remember what was actually chosen. Everything downstream that needs to name a segment
	// re-derived this from session flags instead, and got it wrong for direct Cast: that path
	// remuxes to MPEG-TS but satisfies none of the fMP4 exclusions, so a completed playlist was
	// rebuilt advertising `.m4s` files that were never written. The receiver then asked for
	// segment0.m4s, got nothing, and stopped. One recorded fact beats six reconstructions.
	session.mu.Lock()
	session.SegmentExt = segmentExt
	session.mu.Unlock()

	// Audio handling
	audioCodecHandled := false

	aacLayout := hlsAACChannelLayoutLabel(session.PlaybackTarget)
	// The audio the receiver actually decodes. Channels are only known when we
	// encode it ourselves; a copied track's channel count is not probed.
	castPlanAudioCodec, castPlanAudioChannels := "", 0
	audioCopied := false

	// Check if a specific incompatible audio track was selected (TrueHD, DTS, etc.)
	if mappedSpecificAudio && session.AudioTrackIndex >= 0 {
		for i := range audioStreams {
			if audioStreams[i].Index == session.AudioTrackIndex {
				needsTranscode := IsIncompatibleAudioCodec(audioStreams[i].Codec) && !session.audioTranscodingDisabled()
				if needsTranscode {

					// Transcode selected incompatible track to AAC.
					// Web: stereo for MSE. Cast: stereo unless receiver allows multichannel.
					// Native: 5.1. Always include aresample for TrueHD/DTS timing.
					log.Printf("[hls] session %s: transcoding selected %s track to AAC (%s)", session.ID, audioStreams[i].Codec, aacLayout)
					caps := m.castCapabilities(session)
					env := sessionCastAudioEnvelope(session, caps)
					args = appendAACTranscodeArgs(args, "", env, session.PlaybackTarget, session.TranscodingOffset, applyWebSeekPTSFilters)
					castPlanAudioCodec, castPlanAudioChannels = "aac", castAACChannels(env)
					audioCodecHandled = true
				}
				break
			}
		}
	}

	if !audioCodecHandled {
		if forceAAC {

			// Transcode first audio to AAC, copy others when not Cast.
			// Channel layout: web stereo, cast capability-aware, else 5.1.
			log.Printf("[hls] session %s: forceAAC transcoding primary audio to AAC (%s)", session.ID, aacLayout)
			caps := m.castCapabilities(session)
			env := sessionCastAudioEnvelope(session, caps)
			args = appendAACTranscodeArgs(args, ":0", env, session.PlaybackTarget, session.TranscodingOffset, applyWebSeekPTSFilters)
			castPlanAudioCodec, castPlanAudioChannels = "aac", castAACChannels(env)
			if !session.CastMode {
				args = append(args, "-c:a:1", "copy")
			}
		} else if hasTrueHD && !hasCompatibleAudio && !session.audioTranscodingDisabled() {
			// If only TrueHD exists, we must transcode it.
			log.Printf("[hls] session %s: transcoding TrueHD to AAC (no compatible alternative, %s)", session.ID, aacLayout)
			caps := m.castCapabilities(session)
			env := sessionCastAudioEnvelope(session, caps)
			args = appendAACTranscodeArgs(args, "", env, session.PlaybackTarget, session.TranscodingOffset, applyWebSeekPTSFilters)
			castPlanAudioCodec, castPlanAudioChannels = "aac", castAACChannels(env)
		} else if applyWebSeekPTSFilters && !session.audioTranscodingDisabled() {
			// Compatible audio still needs asetpts after mid-file input seek so A/V clocks match.
			log.Printf("[hls] session %s: re-encoding compatible audio to AAC for web seek timeline reset", session.ID)
			caps := m.castCapabilities(session)
			env := sessionCastAudioEnvelope(session, caps)
			args = appendAACTranscodeArgs(args, "", env, session.PlaybackTarget, session.TranscodingOffset, applyWebSeekPTSFilters)
			castPlanAudioCodec, castPlanAudioChannels = "aac", castAACChannels(env)
		} else {
			// Copy compatible audio
			args = append(args, "-c:a", "copy")
			audioCopied = true
			if selected, ok := selectedAudioStream(audioStreams, session.AudioTrackIndex); ok {
				castPlanAudioCodec = selected.Codec
			}
			if fmp4AACCopyNeedsADTSConversion(needsFmp4, castPlanAudioCodec, directInputPath, session.Path) {
				// MPEG-TS carries AAC as ADTS; the fMP4 muxer refuses it
				// ("Malformed AAC bitstream") unless converted to raw AAC.
				args = append(args, "-bsf:a", "aac_adtstoasc")
				log.Printf("[hls] session %s: converting copied ADTS AAC from MPEG-TS for fMP4 segments", session.ID)
			}
		}
	}

	// Pin the video PTS to a ~0 origin so the same-pass WebVTT (also 0-based) aligns with the
	// video timeline the player exposes. The subtitle itself is added as a second output below.
	if webSubtitleRendition {
		args = append(args, "-muxpreload", "0", "-muxdelay", "0")
	}

	// Whatever the flags above settled on, state the resulting TS origin once. `-muxpreload 0`
	// pins it to zero; otherwise the muxer preloads by its default 1.4s, and a stable cast
	// timeline adds the `-output_ts_offset` applied earlier. A sidecar VTT is 0-based either way,
	// so this is exactly the correction its response has to carry.
	subtitleTimestampBase := mpegtsDefaultPreloadSeconds
	if webSubtitleRendition {
		subtitleTimestampBase = 0
	}
	if stableCastMode && castSegmentStartNumber > 0 {
		subtitleTimestampBase += float64(castSegmentStartNumber) * hlsSegmentDuration
	}
	session.mu.Lock()
	session.SubtitleTimestampBaseSeconds = subtitleTimestampBase
	session.mu.Unlock()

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
	for _, stream := range subtitleStreams {
		if !isTextSubtitleCodec(stream.Codec) {
			log.Printf("[hls] session %s: skipping non-text subtitle stream %d (codec=%q) for sidecar extraction",
				session.ID, stream.Index, stream.Codec)
			continue
		}
		sidecarSubtitles = append(sidecarSubtitles, sidecarSubtitle{
			streamIndex: stream.Index,
			codec:       stream.Codec,
		})
	}
	if len(sidecarSubtitles) > 0 {
		log.Printf("[hls] session %s: will extract %d text-based subtitle tracks to sidecar VTT files",
			session.ID, len(sidecarSubtitles))
	} else if len(subtitleStreams) > 0 {
		log.Printf("[hls] session %s: no text-based subtitles found for sidecar extraction (%d non-text streams skipped)",
			session.ID, len(subtitleStreams))
	}

	// Update segment pattern with correct extension
	segmentPattern = filepath.Join(session.OutputDir, "segment%d"+segmentExt)

	// Determine segment start number - normally 0, but for recovery we continue from where we left off
	segmentStartNum := "0"
	session.mu.RLock()
	isRecovery := session.RecoveryAttempts > 0
	configuredSegmentStart := session.SegmentStartNumber
	session.mu.RUnlock()

	if (stableCastMode && configuredSegmentStart > 0) || stableCopyMode {
		// Stable copy numbering always follows the plan, including a recovery
		// restart at segment 0 (the half-written segment0 file must not shift it).
		segmentStartNum = strconv.Itoa(configuredSegmentStart)
		log.Printf("[hls] session %s: stable cast timeline - starting from logical segment %s", session.ID, segmentStartNum)
	} else if isRecovery {
		// Find highest existing segment and start from the next one
		highestSegment := m.findHighestSegmentNumber(session)
		if highestSegment >= 0 {
			segmentStartNum = strconv.Itoa(highestSegment + 1)
			log.Printf("[hls] session %s: recovery mode - starting from segment %s", session.ID, segmentStartNum)
		}
	}

	// Increase muxing queue size to prevent A/V desync under load
	// Default is 8 packets which can cause sync issues with variable bitrate streams
	if session.audioTranscodingDisabled() {
		// Copied TrueHD and similar tracks are "experimental" for the muxers.
		args = append(args, "-strict", "experimental")
	}
	args = append(args, "-max_muxing_queue_size", "1024")

	// HLS output settings
	hlsInitTime := "1"
	if stableCastMode {
		hlsInitTime = fmt.Sprintf("%.0f", hlsSegmentDuration)
	}
	if stableCopyMode {
		// Cut exactly at the planned keyframes. The segment muxer lists each
		// segment in stream.m3u8 only once it is closed, which is how
		// ServeSegment knows a file is complete (see stableCopySegmentComplete);
		// the playlist clients see is built from the plan, not from this file.
		// Probed once per process (FFmpeg run): never while holding the lock.
		absoluteCutTimes := m.segmentTimesAbsolute()
		runStarts := session.copyStarts()
		cutTimes := stableCopySegmentTimes(runStarts, configuredSegmentStart, absoluteCutTimes)
		session.setCopyRunSegments(len(runStarts))
		if session.CopyPlan.FMP4 {
			args = append(args, stableCopyFMP4MuxerArgs()...)
		} else {
			args = append(args, "-f", "segment", "-segment_format", "mpegts")
		}
		if cutTimes != "" {
			args = append(args,
				"-segment_times", cutTimes,
				"-segment_time_delta", fmt.Sprintf("%.3f", stableCopyCutTolerance),
			)
		} else {
			args = append(args, "-segment_time", "86400") // last segment runs to the end
		}
		args = append(args,
			"-segment_start_number", segmentStartNum,
			"-segment_list", playlistPath,
			"-segment_list_type", "m3u8",
			"-segment_list_size", "0",
			segmentPattern,
		)
	} else if needsFmp4 {
		// Use fMP4 segments for Dolby Vision and HDR10
		// iOS AVPlayer requires fMP4 for proper HEVC/HDR playback

		// First output: HLS stream with video and audio only
		// Use hls_init_time for shorter first segment (faster initial playback)
		args = append(args,
			"-f", "hls",
			"-hls_init_time", hlsInitTime,
			"-hls_time", "2", // Subsequent segments are 2s
			"-hls_list_size", "0",
			"-hls_playlist_type", "event",
			"-hls_flags", "independent_segments+temp_file",
			"-hls_segment_type", "fmp4",
			"-hls_fmp4_init_filename", "init.mp4",
			"-hls_segment_filename", segmentPattern,
			"-movflags", "+faststart+frag_keyframe",
			"-start_number", segmentStartNum,
			playlistPath,
		)

		if len(sidecarSubtitles) > 0 {
			log.Printf("[hls] session %s: %d subtitle tracks will be extracted on demand", session.ID, len(sidecarSubtitles))
		}
	} else {
		// Use MPEG-TS segments for non-HDR content
		// Use hls_init_time for shorter first segment (faster initial playback)
		args = append(args,
			"-f", "hls",
			"-hls_init_time", hlsInitTime,
			"-hls_time", "2", // Subsequent segments are 2s
			"-hls_list_size", "0",
			"-hls_playlist_type", "event",
			"-hls_flags", "independent_segments+temp_file",
			"-hls_segment_type", "mpegts",
			"-hls_segment_filename", segmentPattern,
			"-start_number", segmentStartNum,
			playlistPath,
		)

		if len(sidecarSubtitles) > 0 {
			log.Printf("[hls] session %s: %d subtitle tracks will be extracted on demand", session.ID, len(sidecarSubtitles))
		}
	}

	// The output plan is final here, so this is the one place that knows exactly
	// what the receiver will be handed. Record it on the session; the fetch
	// timeline grades it later without ever asking the device anything.
	m.recordOutputPlan(session, videoCodec, needsVideoTranscode, useWebEncodePlan, webEncodePlan,
		audioStreams, castPlanAudioCodec, castPlanAudioChannels, audioCopied)
	if session.CastMode {
		castPlanVideoCodec := videoCodec
		if needsVideoTranscode {
			castPlanVideoCodec = "h264"
		}
		fingerprint := castVariantsForPlan(castVariantPlan{
			Fmp4:          needsFmp4,
			VideoCodec:    castPlanVideoCodec,
			AudioCodec:    castPlanAudioCodec,
			AudioChannels: castPlanAudioChannels,
		})
		session.mu.Lock()
		session.castVariants = fingerprint
		session.mu.Unlock()
		if fingerprint.empty() {
			log.Printf("[hls] session %s: cast output (fmp4=%v video=%q audio=%q channels=%d) matches no capability variant; playback will not be graded",
				session.ID, needsFmp4, castPlanVideoCodec, castPlanAudioCodec, castPlanAudioChannels)
		} else {
			log.Printf("[hls] session %s: cast output exercises variant %s (fmp4=%v video=%q audio=%q channels=%d)",
				session.ID, fingerprint.Primary, needsFmp4, castPlanVideoCodec, castPlanAudioCodec, castPlanAudioChannels)
		}
	}

	// Second output: the selected subtitle muxed to a single synced WebVTT file in THIS pass
	// (shares the video's -ss/timestamp rebasing). The web overlay fetches it via
	// subtitles_<index>.vtt and renders it with a zero offset. Named to match the path
	// ServeSubtitleTrack serves and clearSessionSegments clears on seek.
	if webSubtitleRendition {
		syncedVTTPath := filepath.Join(session.OutputDir, fmt.Sprintf("subtitles_%d.vtt", webSubtitleAbsIndex))
		if !session.CastMode {
			args = append(args,
				// Keep the media output's make_zero behavior, but do not let it shift this
				// WebVTT output by the duration of a cue that overlaps the seek point.
				"-avoid_negative_ts", "disabled",
			)
		}
		args = append(args,
			"-map", fmt.Sprintf("0:%d", webSubtitleAbsIndex),
			"-c:s", "webvtt",
			"-flush_packets", "1",
			"-f", "webvtt",
			syncedVTTPath,
		)
	}

	ffmpegSetupStart := time.Now()
	log.Printf("[hls] session %s: starting FFmpeg with args: %v", session.ID, args)

	cmd := exec.CommandContext(ctx, m.ffmpegPath, args...)
	if usingPipe {
		// Read errors of the pipe (missing articles) are recorded as for a
		// direct stream; FFmpeg itself only sees its input end.
		pipeReader := m.sourceMonitor(session).wrap(resp.Body, nil, pipeOffset)

		if requireMatroskaAlign {
			alignedReader, dropped, err := alignMatroskaCluster(pipeReader, matroskaMaxClusterScan)
			if err != nil {
				log.Printf("[hls] session %s: failed to locate matroska cluster sync within %d bytes: %v",
					session.ID, matroskaMaxClusterScan, err)
				pipeReader = alignedReader
			} else {
				if dropped > 0 {
					log.Printf("[hls] session %s: aligned matroska cluster after discarding %d bytes", session.ID, dropped)
				}
				pipeReader = alignedReader
			}
		}

		if len(headerPrefix) > 0 {
			log.Printf("[hls] session %s: prepended %d bytes of container header to pipe input", session.ID, len(headerPrefix))
			pipeReader = io.MultiReader(bytes.NewReader(headerPrefix), pipeReader)
		}

		// Wrap with throttled reader to slow down input when buffer gets too far ahead
		// This prevents excessive disk usage from segments generated faster than playback
		throttledPipe := newThrottledReader(pipeReader, session)

		// Wrap with debug reader to track bytes read and detect when source stream ends
		debugPipe := newDebugReader(throttledPipe, session.ID)
		cmd.Stdin = debugPipe
		log.Printf("[hls] session %s: SOURCE_STREAM started (with throttling and debug reader)", session.ID)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		log.Printf("[hls] session %s: failed to create stderr pipe: %v", session.ID, err)
		return fmt.Errorf("stderr pipe: %w", err)
	}

	log.Printf("[hls] session %s: starting FFmpeg process", session.ID)
	if err := cmd.Start(); err != nil {
		log.Printf("[hls] session %s: FFmpeg start failed: %v", session.ID, err)
		return fmt.Errorf("ffmpeg start: %w", err)
	}

	session.mu.Lock()
	session.FFmpegCmd = cmd
	session.FFmpegPID = cmd.Process.Pid
	session.runStartedAt = time.Now()
	session.mu.Unlock()

	log.Printf("[hls] session %s: FFmpeg started (PID=%d) in %v", session.ID, cmd.Process.Pid, time.Since(ffmpegSetupStart))

	// Channel to signal DV metadata parsing errors (only used when DV is enabled)
	dvErrorCh := make(chan struct{}, 1)
	dvErrorDetected := false

	// Channel to signal hevc_metadata filter errors (malformed SEI data)
	hdrMetadataErrorCh := make(chan struct{}, 1)
	hdrMetadataErrorDetected := false

	// Channel to signal input stream errors (usenet disconnections, broken pipe, etc.)
	inputErrorCh := make(chan struct{}, 1)
	inputErrorDetected := false

	// Log FFmpeg errors with timing
	go func() {
		buf := make([]byte, 4096)
		lastLog := time.Now()
		dvErrorCount := 0
		hdrMetadataErrorCount := 0
		inputErrorCount := 0
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				msg := string(buf[:n])
				log.Printf("[hls] session %s ffmpeg stderr (t+%.1fs): %s",
					session.ID, time.Since(startTime).Seconds(), msg)

				// Detect Dolby Vision RPU parsing errors
				// These indicate malformed DV metadata that we should fall back from
				if session.HasDV && !session.DVDisabled {
					if strings.Contains(msg, "dovi_rpu") && strings.Contains(msg, "Failed") {
						dvErrorCount++
						// Signal after seeing multiple errors to avoid false positives
						if dvErrorCount >= 3 {
							select {
							case dvErrorCh <- struct{}{}:
								log.Printf("[hls] session %s: detected persistent DV metadata parsing errors, will restart without DV", session.ID)
							default:
								// Already signaled
							}
						}
					}
				}

				// Detect hevc_metadata bitstream filter errors
				// These occur when streams have malformed SEI data (missing SPS, corrupt NAL units)
				session.mu.RLock()
				hdrMetadataAlreadyDisabled := session.HDRMetadataDisabled
				session.mu.RUnlock()
				if !hdrMetadataAlreadyDisabled {
					if strings.Contains(msg, "hevc_metadata") && strings.Contains(msg, "Failed") {
						hdrMetadataErrorCount++
						// Signal after seeing multiple errors to avoid false positives
						if hdrMetadataErrorCount >= 3 {
							select {
							case hdrMetadataErrorCh <- struct{}{}:
								log.Printf("[hls] session %s: detected persistent hevc_metadata errors (malformed SEI data), will restart without HDR signaling filter", session.ID)
							default:
								// Already signaled
							}
						}
					}
				}

				// Detect output directory missing errors (unexplained directory deletion)
				// This helps debug the mysterious directory deletion issue
				if strings.Contains(msg, "No such file or directory") && strings.Contains(msg, session.OutputDir) {
					log.Printf("[hls] CRITICAL: session %s output directory appears to be missing! dir=%s", session.ID, session.OutputDir)
					// Check if directory actually exists
					if _, statErr := os.Stat(session.OutputDir); os.IsNotExist(statErr) {
						log.Printf("[hls] CONFIRMED: session %s output directory was deleted by external process! dir=%s", session.ID, session.OutputDir)
					}
				}

				// Detect bitstream filter errors (vost/copy errors)
				// These indicate the source stream has malformed data that can't be processed
				// This is a FATAL error - the stream is fundamentally broken and recovery won't help
				isBitstreamError := strings.Contains(msg, "Error applying bitstream filters")
				if isBitstreamError {
					session.mu.Lock()
					session.BitstreamErrors++
					bitstreamCount := session.BitstreamErrors
					alreadyFatal := session.FatalError != ""
					session.mu.Unlock()

					// Mark as fatal after seeing just 3 bitstream errors - this indicates
					// the stream data itself is corrupted, not a transient issue
					if !alreadyFatal && bitstreamCount >= 3 {
						session.mu.Lock()
						session.FatalError = "Stream contains malformed video data that cannot be processed"
						session.FatalErrorTime = time.Now()
						session.mu.Unlock()
						log.Printf("[hls] session %s: FATAL_ERROR - bitstream filter errors indicate corrupted stream data (count: %d)",
							session.ID, bitstreamCount)

						// Kill FFmpeg - no point continuing with a broken stream
						if cmd.Process != nil {
							log.Printf("[hls] session %s: killing FFmpeg due to fatal bitstream error", session.ID)
							_ = cmd.Process.Kill()
						}
					}
				}

				// Detect input stream errors (usenet disconnections, HTTP failures, etc.)
				// These indicate the source stream was interrupted and we should try to recover
				// IMPORTANT: Do NOT treat bitstream filter errors as input errors - they are fatal
				session.mu.RLock()
				inputErrorAlreadyDetected := session.InputErrorDetected
				recoveryAttempts := session.RecoveryAttempts
				session.mu.RUnlock()
				// A follow run reads a local file; its only "input error" is the
				// deliberate stall timeout, which must end the run cleanly rather
				// than kill it for a usenet-style recovery restart.
				if !followInput && !inputErrorAlreadyDetected && recoveryAttempts < hlsMaxRecoveryAttempts && !isBitstreamError {
					// Check for various input error patterns (both pipe/usenet and HTTP/debrid)
					// Note: "Invalid data found when processing input" alone could be bitstream errors,
					// so we only match it when NOT preceded by "Error applying bitstream filters"
					isInputError := strings.Contains(msg, "pipe:") && (strings.Contains(msg, "Invalid") || strings.Contains(msg, "Error") || strings.Contains(msg, "end of file")) ||
						(strings.Contains(msg, "Invalid data found when processing input") && !strings.Contains(msg, "bitstream")) ||
						strings.Contains(msg, "Error while decoding stream") ||
						strings.Contains(msg, "av_read_frame") ||
						strings.Contains(msg, "I/O error") ||
						strings.Contains(msg, "Input/output error") ||
						strings.Contains(msg, "Connection reset") ||
						strings.Contains(msg, "Broken pipe") ||
						(strings.Contains(msg, "end of file") && !strings.Contains(msg, "Discarding")) ||
						// HTTP-specific errors (for debrid direct URLs)
						strings.Contains(msg, "HTTP error") ||
						strings.Contains(msg, "Server returned") ||
						strings.Contains(msg, "Connection refused") ||
						strings.Contains(msg, "Connection timed out") ||
						strings.Contains(msg, "Operation timed out") ||
						strings.Contains(msg, "Failed to connect")

					if isInputError {
						inputErrorCount++
						// Signal after seeing the error (no need for multiple, input errors are definitive)
						if inputErrorCount >= 1 {
							select {
							case inputErrorCh <- struct{}{}:
								log.Printf("[hls] session %s: detected input stream error, will attempt recovery (attempt %d/%d)", session.ID, recoveryAttempts+1, hlsMaxRecoveryAttempts)
							default:
								// Already signaled
							}
						}
					}
				}

				// Track if this is progress info (frame=, fps=, etc.)
				if strings.Contains(msg, "frame=") || strings.Contains(msg, "fps=") {
					if time.Since(lastLog) > 5*time.Second {
						log.Printf("[hls] session %s: FFmpeg still processing (PID=%d, elapsed=%v)",
							session.ID, cmd.Process.Pid, time.Since(startTime))
						lastLog = time.Now()
					}
				}
			}
			if err != nil {
				break
			}
		}
	}()

	// Monitor for DV errors and kill FFmpeg if detected
	go func() {
		select {
		case <-dvErrorCh:
			dvErrorDetected = true
			session.mu.Lock()
			session.DVDisabled = true
			session.mu.Unlock()
			log.Printf("[hls] session %s: killing FFmpeg due to DV metadata errors", session.ID)
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-ctx.Done():
			// Context cancelled, no action needed
		}
	}()

	// Monitor for hevc_metadata errors and kill FFmpeg if detected
	go func() {
		select {
		case <-hdrMetadataErrorCh:
			hdrMetadataErrorDetected = true
			session.mu.Lock()
			session.HDRMetadataDisabled = true
			session.mu.Unlock()
			log.Printf("[hls] session %s: killing FFmpeg due to hevc_metadata errors (malformed SEI)", session.ID)
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-ctx.Done():
			// Context cancelled, no action needed
		}
	}()

	// Monitor for input stream errors and kill FFmpeg for recovery
	go func() {
		select {
		case <-inputErrorCh:
			inputErrorDetected = true
			session.mu.Lock()
			session.InputErrorDetected = true
			session.mu.Unlock()
			log.Printf("[hls] session %s: killing FFmpeg due to input stream error (will attempt recovery)", session.ID)
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-ctx.Done():
			// Context cancelled, no action needed
		}
	}()

	// Start a goroutine to periodically log performance metrics
	perfDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				session.mu.RLock()
				pid := session.FFmpegPID
				bytesStreamed := session.BytesStreamed
				segmentsCreated := session.SegmentsCreated
				session.mu.RUnlock()

				elapsed := time.Since(startTime)
				var memStats runtime.MemStats
				runtime.ReadMemStats(&memStats)

				log.Printf("[hls] session %s: PERF_CHECK elapsed=%v goroutines=%d memory_alloc=%d MB segments=%d bytes=%d pid=%d",
					session.ID, elapsed, runtime.NumGoroutine(), memStats.Alloc/1024/1024,
					segmentsCreated, bytesStreamed, pid)

				// Try to read /proc/{pid}/stat for CPU usage if available
				if pid > 0 {
					m.logProcessCPU(session.ID, pid)
				}

			case <-perfDone:
				return
			}
		}
	}()

	// Start idle timeout monitoring goroutine
	idleTimeout := hlsIdleTimeout
	if followInput {
		idleTimeout = hlsGrowingIdleTimeout
	}
	idleDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(5 * time.Second) // Check every 5 seconds
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				session.mu.RLock()
				lastRequest := session.LastSegmentRequest
				segmentCount := session.SegmentRequestCount
				completed := session.Completed
				session.mu.RUnlock()

				// Don't check idle timeout if already completed
				if completed {
					return
				}

				// Don't trigger timeout if we've detected bitstream filter errors (will restart)
				session.mu.RLock()
				hdrMetadataDisabled := session.HDRMetadataDisabled
				dvDisabledForRestart := session.DVDisabled && session.HasDV
				session.mu.RUnlock()
				if hdrMetadataDisabled || dvDisabledForRestart {
					// Skip timeout - error recovery will handle restart
					return
				}

				idleTime := time.Since(lastRequest)
				sessionAge := time.Since(session.CreatedAt)

				// Check for startup timeout when no segments have been requested yet
				if segmentCount == 0 {
					var shouldKill bool
					var reason string

					// Check if FFmpeg has generated any segments
					highestGenerated := m.findHighestSegmentNumber(session)

					if highestGenerated < 0 && sessionAge > hlsStartupTimeout {
						// No segments generated after 30s - FFmpeg is truly stuck
						shouldKill = true
						reason = fmt.Sprintf("no segments generated after %v", sessionAge.Round(time.Second))
					} else if session.PrequeueType == "details" && sessionAge > hlsDetailsPrequeueTimeout {
						// Details page prequeue - user opened details but didn't play within 2 min
						shouldKill = true
						reason = fmt.Sprintf("details prequeue not started after %v", sessionAge.Round(time.Second))
					}
					// Next episode prequeue: no timeout - throttle limits buffering, cleanup handles abandonment

					if shouldKill {
						log.Printf("[hls] session %s: STARTUP_TIMEOUT - %s", session.ID, reason)

						session.mu.Lock()
						session.IdleTimeoutTriggered = true
						session.mu.Unlock()

						if session.Cancel != nil {
							session.Cancel()
						}

						if cmd != nil && cmd.Process != nil {
							log.Printf("[hls] session %s: killing startup-timeout FFmpeg process (PID=%d)",
								session.ID, cmd.Process.Pid)
							_ = cmd.Process.Kill()
						}
						return
					}
				}

				// Enforce idle timeout if we've had at least one segment request
				if segmentCount > 0 && idleTime > idleTimeout {
					log.Printf("[hls] session %s: IDLE_TIMEOUT triggered after %v (last request %v ago, %d segments served)",
						session.ID, idleTimeout, idleTime, segmentCount)

					session.mu.Lock()
					session.IdleTimeoutTriggered = true
					session.mu.Unlock()

					// Cancel the context to stop FFmpeg
					if session.Cancel != nil {
						session.Cancel()
					}

					// Kill the FFmpeg process if it's still running
					if cmd != nil && cmd.Process != nil {
						log.Printf("[hls] session %s: killing idle FFmpeg process (PID=%d)",
							session.ID, cmd.Process.Pid)
						_ = cmd.Process.Kill()
					}
					return
				}

			case <-idleDone:
				return
			}
		}
	}()

	// Start rate limiting goroutine to pause FFmpeg when too far ahead of player
	rateLimitDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(2 * time.Second) // Check every 2 seconds
		defer ticker.Stop()
		var lastSkipLog time.Time

		for {
			select {
			case <-ticker.C:
				session.mu.RLock()
				maxRequested := session.MaxSegmentRequested
				completed := session.Completed
				pid := session.FFmpegPID
				outputDir := session.OutputDir
				// TESTING: hasDV/hasHDR unused since we always use .m4s
				_ = session.HasDV
				_ = session.HasHDR
				session.mu.RUnlock()

				// Don't rate limit if completed or player hasn't requested any segments yet
				if completed || maxRequested < 0 || pid == 0 {
					// Log why we're skipping (every 30 seconds to avoid spam)
					if maxRequested < 0 && time.Since(lastSkipLog) > 30*time.Second {
						log.Printf("[hls] session %s: RATE_LIMIT skipped - no playback position reported (maxRequested=%d). Frontend should send ?time=<seconds> with keepalive.",
							session.ID, maxRequested)
						lastSkipLog = time.Now()
					}
					continue
				}

				// Find segment files on disk (check both .m4s and .ts)
				segmentFiles, _ := filepath.Glob(filepath.Join(outputDir, "segment*.m4s"))
				if len(segmentFiles) == 0 {
					segmentFiles, _ = filepath.Glob(filepath.Join(outputDir, "segment*.ts"))
				}
				if len(segmentFiles) == 0 {
					segmentFiles, _ = filepath.Glob(filepath.Join(outputDir, "segment*.mp4"))
				}

				// Find highest segment number from filenames (not just count, since cleanup removes old ones)
				highestSegment := -1
				for _, f := range segmentFiles {
					base := filepath.Base(f)
					var segNum int
					if _, err := fmt.Sscanf(base, "segment%d", &segNum); err == nil {
						if segNum > highestSegment {
							highestSegment = segNum
						}
					}
				}

				// Segment cleanup now happens in ServeSegment after each segment is served.
				// The playlist is filtered to exclude deleted segments.

				// Skip rate limiting if no segments found yet
				if highestSegment < 0 {
					continue
				}

				// SIGSTOP/SIGCONT disabled - using throttledReader for rate limiting instead
				// The throttledReader applies backpressure on the input pipe, which is
				// smoother than pausing/resuming the ffmpeg process
				_ = highestSegment

			case <-rateLimitDone:
				// Ensure FFmpeg is resumed before exiting
				session.mu.RLock()
				paused := session.Paused
				pid := session.FFmpegPID
				session.mu.RUnlock()
				if paused && pid > 0 {
					_ = resumeProcess(pid)
					session.mu.Lock()
					session.Paused = false
					session.mu.Unlock()
					log.Printf("[hls] session %s: resumed FFmpeg on rate limit shutdown", session.ID)
				}
				return
			}
		}
	}()

	// Wait for FFmpeg to complete
	log.Printf("[hls] session %s: waiting for FFmpeg to complete", session.ID)
	waitStart := time.Now()
	err = cmd.Wait()
	waitDuration := time.Since(waitStart)

	// Clean up throttling proxy if we used one
	if proxy != nil {
		log.Printf("[hls] session %s: closing throttling proxy", session.ID)
		proxy.Close()
	}

	// Log FFmpeg exit details
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	thisPid := cmd.Process.Pid
	log.Printf("[hls] session %s: FFMPEG_EXIT - exitCode=%d waitDuration=%v err=%v ctxErr=%v pid=%d",
		session.ID, exitCode, waitDuration, err, ctx.Err(), thisPid)

	// Signal monitoring goroutines to stop
	close(perfDone)
	close(idleDone)
	close(rateLimitDone)

	// Check if this FFmpeg instance is still the current one for this session
	// If not, a seek has replaced this FFmpeg with a new one - just exit quietly
	session.mu.RLock()
	currentPid := session.FFmpegPID
	session.mu.RUnlock()
	if currentPid != thisPid {
		// Either superseded by a new FFmpeg (currentPid != 0) or reset during seek (currentPid == 0)
		log.Printf("[hls] session %s: FFmpeg (pid=%d) superseded (current pid=%d), skipping completion handling",
			session.ID, thisPid, currentPid)
		return nil
	}

	session.mu.RLock()
	stopped := session.Stopped
	session.mu.RUnlock()
	if stopped {
		log.Printf("[hls] session %s: FFmpeg stopped by explicit cleanup, skipping recovery", session.ID)
		return nil
	}

	completionTime := time.Since(startTime)

	// Check if we have a fatal error (e.g., bitstream filter errors) - if so, skip ALL recovery
	session.mu.RLock()
	fatalError := session.FatalError
	session.mu.RUnlock()

	if fatalError != "" {
		log.Printf("[hls] session %s: FFmpeg terminated with FATAL ERROR after %v: %s (no recovery possible)",
			session.ID, completionTime, fatalError)
		session.mu.Lock()
		session.Completed = true
		session.mu.Unlock()
		return fmt.Errorf("fatal stream error: %s", fatalError)
	}

	// Check if we killed FFmpeg due to DV errors - if so, restart without DV
	// Use session.DVDisabled (set under lock) to avoid race with the error detection goroutine
	session.mu.RLock()
	dvWasDisabled := session.DVDisabled
	session.mu.RUnlock()

	if dvErrorDetected && dvWasDisabled {
		log.Printf("[hls] session %s: FFmpeg was killed due to DV metadata errors after %v, restarting without DV processing", session.ID, completionTime)

		// Clean up the output directory for fresh start
		m.resetOutputForFilterRestart(session)

		// Reset session state for restart
		session.mu.Lock()
		session.FFmpegCmd = nil
		session.FFmpegPID = 0
		session.Completed = false
		session.FinalSegmentCount = -1 // Reset since we're restarting transcoding
		session.SegmentsCreated = 0
		session.BytesStreamed = 0
		session.SegmentRequestCount = 0
		session.CreatedAt = time.Now() // Reset so startup timeout doesn't immediately fire
		session.LastSegmentRequest = time.Now()
		session.mu.Unlock()

		// Restart transcoding - DVDisabled is already set to true
		log.Printf("[hls] session %s: restarting transcoding with DV disabled (will use HDR10 base layer)", session.ID)
		return m.startTranscoding(ctx, session, forceAAC)
	}

	// Check if we killed FFmpeg due to hevc_metadata errors - restart without the filter
	session.mu.RLock()
	hdrMetadataWasDisabled := session.HDRMetadataDisabled
	session.mu.RUnlock()

	if hdrMetadataErrorDetected && hdrMetadataWasDisabled {
		log.Printf("[hls] session %s: FFmpeg was killed due to hevc_metadata errors after %v, restarting without HDR signaling filter", session.ID, completionTime)

		// Clean up the output directory for fresh start
		m.resetOutputForFilterRestart(session)

		// Reset session state for restart
		session.mu.Lock()
		session.FFmpegCmd = nil
		session.FFmpegPID = 0
		session.Completed = false
		session.FinalSegmentCount = -1 // Reset since we're restarting transcoding
		session.SegmentsCreated = 0
		session.BytesStreamed = 0
		session.SegmentRequestCount = 0
		session.CreatedAt = time.Now() // Reset so startup timeout doesn't immediately fire
		session.LastSegmentRequest = time.Now()
		session.mu.Unlock()

		// Restart transcoding - HDRMetadataDisabled is already set to true
		log.Printf("[hls] session %s: restarting transcoding without hevc_metadata filter (stream will still play, but may lack proper HDR color signaling)", session.ID)
		return m.startTranscoding(ctx, session, forceAAC)
	}

	// Check if we killed FFmpeg due to input stream errors (usenet disconnect) - attempt recovery
	session.mu.RLock()
	inputWasErrored := session.InputErrorDetected
	recoveryAttempts := session.RecoveryAttempts
	cachedForceAAC := session.forceAAC
	session.mu.RUnlock()

	if inputErrorDetected && inputWasErrored && recoveryAttempts < hlsMaxRecoveryAttempts {
		// Find the highest segment number to calculate where to resume
		highestSegment := m.findHighestSegmentNumber(session)
		if highestSegment < 0 {
			highestSegment = 0
		}

		// Calculate new transcoding offset based on segments already created
		// Each segment is hlsSegmentDuration seconds
		// Use TranscodingOffset as base (not StartOffset) - StartOffset is the original user position
		newTranscodingOffset, resumeSegment := m.recoveryResumePoint(session, highestSegment)

		// Don't exceed the total duration
		if session.Duration > 0 && newTranscodingOffset >= session.Duration {
			log.Printf("[hls] session %s: input error recovery would exceed duration (offset %.2f >= duration %.2f), marking complete",
				session.ID, newTranscodingOffset, session.Duration)
			session.mu.Lock()
			session.Completed = true
			session.mu.Unlock()
			return nil
		}

		log.Printf("[hls] session %s: input error recovery - highest segment=%d, new transcoding offset=%.2fs (was %.2fs), attempt %d/%d",
			session.ID, highestSegment, newTranscodingOffset, session.TranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)

		// DON'T clean up existing segments - we want to keep them for seamless playback
		// Only remove the potentially incomplete last segment and playlist (will be regenerated)
		// Actually, let's keep everything and let FFmpeg overwrite the playlist
		// The existing segments are still valid and can be served

		// Reset session state for restart, but keep track of progress
		// NOTE: We update TranscodingOffset, NOT StartOffset - StartOffset is the original user position
		session.mu.Lock()
		session.FFmpegCmd = nil
		session.FFmpegPID = 0
		session.Completed = false
		session.InputErrorDetected = false // Reset so we can detect new errors
		session.RecoveryAttempts++
		session.TranscodingOffset = newTranscodingOffset // Update transcoding offset to resume position
		if resumeSegment >= 0 {
			session.SegmentStartNumber = resumeSegment
		}
		session.CreatedAt = time.Now() // Reset so startup timeout doesn't immediately fire
		session.LastSegmentRequest = time.Now()
		// Keep SegmentsCreated, BytesStreamed, SegmentRequestCount as-is for tracking
		session.mu.Unlock()

		// Create a new background context for the restart (old context may be cancelled)
		newCtx, newCancel := context.WithCancel(context.Background())
		session.mu.Lock()
		session.Cancel = newCancel
		session.mu.Unlock()

		// Brief delay before reconnecting to allow usenet connection to stabilize
		log.Printf("[hls] session %s: waiting 2 seconds before recovery restart", session.ID)
		time.Sleep(2 * time.Second)

		// Restart transcoding from the new offset
		// Subtitles will be re-extracted from TranscodingOffset (same as seek behavior)
		log.Printf("[hls] session %s: restarting transcoding from %.2fs after input error (recovery attempt %d/%d)",
			session.ID, newTranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)
		return m.startTranscoding(newCtx, session, cachedForceAAC)
	}

	// Calculate expected vs actual segments for debugging
	// Use TranscodingOffset since that's where FFmpeg started from
	highestSegment := m.findHighestSegmentNumber(session)
	expectedDuration := session.Duration - session.TranscodingOffset
	expectedSegments := 0
	if expectedDuration > 0 {
		expectedSegments = int(expectedDuration / hlsSegmentDuration)
	}
	if stableCopyMode {
		expectedSegments = len(session.copyStarts())
	}
	actualSegments := highestSegment + 1
	completionPercent := 0.0
	if expectedSegments > 0 {
		completionPercent = float64(actualSegments) / float64(expectedSegments) * 100
	}

	session.mu.RLock()
	idleTriggered := session.IdleTimeoutTriggered
	hardwareFallbackAttempted := session.HardwareFallbackAttempted
	session.mu.RUnlock()

	// A tiny probe can succeed while the real graph fails because of source
	// dimensions/pixel format, device loss, or exhausted driver sessions. If
	// hardware fails before producing any media, retry this session once with a
	// fully software encode/tone-map plan and temporarily quarantine the
	// hardware choice for subsequent sessions.
	if useWebEncodePlan && shouldFallbackHardwareEncode(
		err, ctx.Err(), idleTriggered, inputWasErrored, webEncodePlan, actualSegments, hardwareFallbackAttempted,
	) {
		log.Printf("[hls] session %s: hardware encoder %s failed before producing a segment; retrying with software encoding",
			session.ID, webEncodePlan.Kind)
		m.markHWAccelFailed(webEncodePlan.Kind)
		files, _ := filepath.Glob(filepath.Join(session.OutputDir, "*"))
		for _, file := range files {
			_ = os.Remove(file)
		}
		session.mu.Lock()
		session.FFmpegCmd = nil
		session.FFmpegPID = 0
		session.Completed = false
		session.FinalSegmentCount = -1
		session.SegmentsCreated = 0
		session.TonemappedToSDR = false
		session.HardwareFallbackAttempted = true
		session.forceSoftwareEncode = true
		session.CreatedAt = time.Now()
		session.LastSegmentRequest = time.Now()
		session.mu.Unlock()
		return m.startTranscoding(ctx, session, cachedForceAAC)
	}

	session.mu.Lock()
	session.Completed = true
	session.FinalSegmentCount = highestSegment // Track actual highest segment created
	session.mu.Unlock()

	if followInput && stableCopyMode {
		// The copy timeline settles from its own index, not from what this
		// run segmented.
		m.extendGrowingCopy(context.Background(), session, true)
	} else if followInput {
		m.settleGrowingRun(session)
	}

	if err != nil && ctx.Err() == nil && !idleTriggered {
		log.Printf("[hls] session %s: FFmpeg failed after %v: %v", session.ID, completionTime, err)
		return fmt.Errorf("ffmpeg wait: %w", err)
	}

	// Detailed completion logging
	log.Printf("[hls] session %s: TRANSCODING_COMPLETE - duration=%.2fs transcodingOffset=%.2fs expectedDuration=%.2fs",
		session.ID, session.Duration, session.TranscodingOffset, expectedDuration)
	log.Printf("[hls] session %s: TRANSCODING_COMPLETE - expectedSegments=%d actualSegments=%d (highest=%d) completion=%.1f%%",
		session.ID, expectedSegments, actualSegments, highestSegment, completionPercent)

	// Check if this completion was due to a user-initiated seek (skip recovery)
	session.mu.RLock()
	seekInProgress := session.SeekInProgress
	session.mu.RUnlock()

	if seekInProgress {
		log.Printf("[hls] session %s: transcoding cancelled for user seek, skipping recovery",
			session.ID)
		return nil
	}

	if idleTriggered {
		log.Printf("[hls] session %s: transcoding stopped due to IDLE_TIMEOUT after %v (bytes streamed: %d, segments: %d)",
			session.ID, completionTime, session.BytesStreamed, session.SegmentsCreated)
	} else if completionPercent < 95 && expectedSegments > 0 && (err != nil || inputErrorDetected) {
		// Only trigger premature completion recovery if there was actual evidence of failure:
		// - FFmpeg exited with non-zero code (err != nil), OR
		// - Input errors were detected (connection issues, etc.)
		// If FFmpeg exited cleanly (code 0) with no errors, the metadata duration was likely wrong
		// and we should trust that FFmpeg processed the complete file.
		log.Printf("[hls] session %s: PREMATURE_COMPLETION at %.1f%% (expected %d segments, got %d)",
			session.ID, completionPercent, expectedSegments, actualSegments)

		// Attempt recovery if we haven't exhausted retries
		if recoveryAttempts < hlsMaxRecoveryAttempts {
			// Calculate new transcoding offset based on segments already created
			// Use TranscodingOffset (not StartOffset) as base - StartOffset is the original user position
			newTranscodingOffset, resumeSegment := m.recoveryResumePoint(session, highestSegment)

			// Don't exceed the total duration
			if session.Duration > 0 && newTranscodingOffset >= session.Duration {
				log.Printf("[hls] session %s: premature completion recovery would exceed duration (offset %.2f >= duration %.2f), marking complete",
					session.ID, newTranscodingOffset, session.Duration)
				return nil
			}

			log.Printf("[hls] session %s: premature completion recovery - highest segment=%d, new transcoding offset=%.2fs (was %.2fs), attempt %d/%d",
				session.ID, highestSegment, newTranscodingOffset, session.TranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)

			// Reset session state for restart
			// NOTE: We update TranscodingOffset, NOT StartOffset - StartOffset is the original user position
			// and must remain unchanged so the frontend displays correct times
			session.mu.Lock()
			session.FFmpegCmd = nil
			session.FFmpegPID = 0
			session.Completed = false
			session.RecoveryAttempts++
			session.TranscodingOffset = newTranscodingOffset
			if resumeSegment >= 0 {
				session.SegmentStartNumber = resumeSegment
			}
			session.CreatedAt = time.Now()
			session.LastSegmentRequest = time.Now()
			session.mu.Unlock()

			// Create a new background context for the restart
			newCtx, newCancel := context.WithCancel(context.Background())
			session.mu.Lock()
			session.Cancel = newCancel
			session.mu.Unlock()

			// Brief delay before reconnecting
			log.Printf("[hls] session %s: waiting 2 seconds before recovery restart", session.ID)
			time.Sleep(2 * time.Second)

			// Restart transcoding from the new offset
			// Subtitles will be re-extracted from TranscodingOffset (same as seek behavior)
			log.Printf("[hls] session %s: restarting transcoding from %.2fs after premature completion (recovery attempt %d/%d)",
				session.ID, newTranscodingOffset, recoveryAttempts+1, hlsMaxRecoveryAttempts)
			return m.startTranscoding(newCtx, session, cachedForceAAC)
		}
		log.Printf("[hls] session %s: premature completion recovery exhausted (%d/%d attempts)",
			session.ID, recoveryAttempts, hlsMaxRecoveryAttempts)
		session.noteRecoveryExhausted()
	} else if completionPercent < 95 && expectedSegments > 0 {
		// Segment count mismatch but FFmpeg exited cleanly - likely incorrect metadata duration
		log.Printf("[hls] session %s: transcoding completed in %v with segment mismatch (%.1f%% - expected %d segments, got %d) - FFmpeg exited cleanly so metadata duration was likely incorrect",
			session.ID, completionTime, completionPercent, expectedSegments, actualSegments)
	} else {
		log.Printf("[hls] session %s: transcoding completed successfully in %v (bytes streamed: %d, segments: %d)",
			session.ID, completionTime, session.BytesStreamed, session.SegmentsCreated)
	}
	return nil
}
