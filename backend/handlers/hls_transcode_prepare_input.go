package handlers

import (
	"log"
	"novastream/services/castcaps"
	"runtime"
	"strings"
	"time"
)

func (tr *transcodeRun) prepareInput() (done bool) {
	tr.startTime = time.Now()
	tr.session.disableUnsafeDirectCast(tr.m.castCapabilities(tr.session))
	tr.stableCastMode = tr.session.usesStableCastTimeline()
	tr.stableCopyMode = tr.session.usesStableCopyTimeline()
	if tr.stableCastMode {
		// Legacy Cast output must not depend on receiver/TV Dolby passthrough support.
		tr.forceAAC = true
	}

	// Cache forceAAC for recovery restarts
	tr.session.mu.Lock()
	if tr.session.Stopped {
		tr.session.mu.Unlock()
		log.Printf("[hls] session %s: transcoding start skipped because the session was stopped", tr.session.ID)
		tr.ret0 = nil
		return true
	}
	tr.session.forceAAC = tr.forceAAC
	tr.session.mu.Unlock()

	log.Printf("[hls] session %s: starting transcoding pipeline", tr.session.ID)
	log.Printf("[hls] session %s: initial memory stats - goroutines=%d", tr.session.ID, runtime.NumGoroutine())

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	log.Printf("[hls] session %s: memory - alloc=%d MB, sys=%d MB, numGC=%d",
		tr.session.ID, memStats.Alloc/1024/1024, memStats.Sys/1024/1024, memStats.NumGC)

	if tr.session.TranscodingOffset > 0 {
		log.Printf("[hls] session %s: applying transcoding offset %.3fs", tr.session.ID, tr.session.TranscodingOffset)
	}

	// Use cached probe data from CreateSession if available, otherwise probe now (recovery case)

	if tr.session.ProbeData != nil {
		// Use cached unified probe results - no additional ffprobe calls needed
		tr.audioStreams = tr.session.ProbeData.AudioStreams
		tr.subtitleStreams = tr.session.ProbeData.SubtitleStreams
		tr.hasTrueHD = tr.session.ProbeData.HasTrueHD
		tr.hasCompatibleAudio = tr.session.ProbeData.HasCompatibleAudio
		log.Printf("[hls] session %s: using cached probe data (audioStreams=%d, subStreams=%d, hasTrueHD=%v, hasCompatibleAudio=%v)",
			tr.session.ID, len(tr.audioStreams), len(tr.subtitleStreams), tr.hasTrueHD, tr.hasCompatibleAudio)
	} else {
		// Fallback: probe now (for recovery restarts or if unified probe failed)
		log.Printf("[hls] session %s: no cached probe data, probing now", tr.session.ID)
		tr.audioStreams, tr.hasTrueHD, tr.hasCompatibleAudio, _ = tr.m.probeAudioStreams(tr.ctx, tr.session.Path)
		if tr.session.SubtitleTrackIndex >= 0 {
			if streams, err := tr.m.probeSubtitleStreams(tr.ctx, tr.session.Path); err == nil {
				tr.subtitleStreams = streams
			} else {
				log.Printf("[hls] session %s: subtitle probe failed: %v", tr.session.ID, err)
			}
		}
	}

	if tr.hasTrueHD {
		log.Printf("[hls] session %s: TrueHD audio detected, will handle appropriately", tr.session.ID)
		if !tr.hasCompatibleAudio {
			// Force AAC transcoding if no compatible audio found
			log.Printf("[hls] session %s: no compatible audio found, forcing AAC transcoding", tr.session.ID)
			tr.forceAAC = true
		}
	}

	// For fMP4 output (DV/HDR), if audio is not compatible with MP4 container (e.g., pcm_bluray),
	// force AAC transcoding to avoid "codec not currently supported in container" errors
	if !tr.hasCompatibleAudio && (tr.session.HasDV || tr.session.HasHDR) {
		log.Printf("[hls] session %s: fMP4 output with incompatible audio codec, forcing AAC transcoding", tr.session.ID)
		tr.forceAAC = true
	}

	if len(tr.audioStreams) == 0 && (tr.session.HasDV || tr.session.HasHDR) {
		log.Printf("[hls] session %s: audio probe returned no streams and fMP4 output required; forcing AAC transcoding for safety", tr.session.ID)
		tr.forceAAC = true
	}

	if tr.session.audioTranscodingDisabled() && tr.forceAAC {
		// Audio transcoding disabled (server-wide or Jellyfin bridge): copied whatever it is,
		// unless no segment container can hold it.
		if selected, ok := mappedAudioStream(tr.audioStreams, tr.session.AudioTrackIndex, tr.hasTrueHD, tr.hasCompatibleAudio); ok && audioUnfitForSegments(selected.Codec) {
			log.Printf("[hls] session %s: audio transcoding disabled, but %s cannot be stored in HLS segments; converting it to AAC", tr.session.ID, selected.Codec)
		} else {
			log.Printf("[hls] session %s: audio transcoding disabled; copying audio instead of converting it to AAC", tr.session.ID)
			tr.forceAAC = false
		}
	}

	if tr.session.DirectCastMode && !tr.forceAAC && directCastAudioNeedsAAC(tr.audioStreams, tr.session.AudioTrackIndex) {
		caps := tr.m.castCapabilities(tr.session)
		if caps.Supports(castcaps.VariantTSAC3) && isSelectedAudioDolby(tr.audioStreams, tr.session.AudioTrackIndex) {
			log.Printf("[hls] session %s: receiver supports AC-3; copying Dolby audio in direct Cast mode", tr.session.ID)
		} else {
			log.Printf("[hls] session %s: direct Cast audio is not AAC; re-encoding audio only so the receiver can decode it (video stays copied)", tr.session.ID)
			tr.forceAAC = true
			tr.session.mu.Lock()
			tr.session.forceAAC = true
			tr.session.mu.Unlock()
		}
	}

	if tr.stableCopyMode && !tr.forceAAC {
		// Browsers decode AAC (and MP3) natively but not AC-3/E-AC-3/DTS in
		// MSE; only the audio is converted, the video stays copied. Clients
		// that declared more HLS audio codecs keep those as they are. AAC
		// with more than two channels (or an unknown count) is converted to
		// stereo for a browser too: MSE plays multichannel AAC unreliably.
		if selected, ok := mappedAudioStream(tr.audioStreams, tr.session.AudioTrackIndex, tr.hasTrueHD, tr.hasCompatibleAudio); !ok || stableCopyAudioNeedsAAC(selected, tr.session) {
			tr.forceAAC = true
			tr.session.mu.Lock()
			tr.session.forceAAC = true
			tr.session.mu.Unlock()
		}
	}
	if !tr.forceAAC && tr.session.clientDisallowsAudioCopy() {
		// The Jellyfin bridge's client disallowed audio stream copy: the
		// audio is converted to AAC, AAC included.
		tr.forceAAC = true
		tr.session.mu.Lock()
		tr.session.forceAAC = true
		tr.session.mu.Unlock()
	}

	// For seeking to work with -c:v copy, we need a seekable input
	// Check if we can get a direct HTTP URL instead of using a pipe
	log.Printf("[hls] session %s: checking for direct URL support (transcodingOffset=%.3f)", tr.session.ID, tr.session.TranscodingOffset)
	var directURL string
	directURL, tr.hasDirectURL = tr.m.getDirectURL(tr.ctx, tr.session)
	if tr.hasDirectURL {
		videoTracef("[hls] session %s: got direct URL", tr.session.ID)
	} else {
		log.Printf("[hls] session %s: no direct URL available, using pipe", tr.session.ID)
	}

	// URL for FFmpeg to use (via throttling proxy)

	// proxy server to close when done

	// For remote direct URLs, use a throttling proxy so FFmpeg can use HTTP Range requests for
	// seeking while we still control the download speed. Local providers return filesystem paths;
	// pass those straight to FFmpeg instead of treating them as HTTP URLs.
	if tr.hasDirectURL {
		if isHTTPDirectURL(directURL) {
			videoTracef("[hls] session %s: setting up throttling proxy for direct URL", tr.session.ID)

			var err error
			tr.proxy, tr.proxyURL, err = newThrottlingProxy(directURL, tr.session, tr.m.applyExternalUsenetWebDAVAuth, tr.m.sourceMonitor(tr.session))
			if err != nil {
				log.Printf("[hls] session %s: failed to create throttling proxy: %v, falling back to pipe", tr.session.ID, err)
				tr.hasDirectURL = false // Fall through to pipe handling
			} else {
				log.Printf("[hls] session %s: throttling proxy ready at %s", tr.session.ID, tr.proxyURL)
			}
		} else {
			tr.directInputPath = strings.TrimSpace(directURL)
			log.Printf("[hls] session %s: FFmpeg will read direct local input: %s", tr.session.ID, tr.directInputPath)
		}
	}

	// Watch-while-recording: follow the local file while the recording runs.
	tr.session.mu.RLock()
	growingSource := tr.session.GrowingSource
	tr.session.mu.RUnlock()
	tr.followInput = false
	if growingSource {
		tr.followInput = shouldFollowGrowingInput(growingSource, tr.directInputPath, tr.m.sourceIsGrowing(tr.ctx, tr.session.Path))
		tr.session.mu.Lock()
		tr.session.SourceGrowing = tr.followInput
		tr.session.mu.Unlock()
		log.Printf("[hls] session %s: growing source follow=%v (local input=%v)", tr.session.ID, tr.followInput, tr.directInputPath != "")
	}
	// A growing copy timeline restarted further in begins reading at the
	// segment's place in the file: a seek searches up to the end of the file,
	// where a following input waits for more data on every probe
	// (hls_growing_copy.go). Without a known place the run does not follow.
	tr.growingSkip, tr.growingStart = int64(-1), 0.0
	if tr.followInput && tr.stableCopyMode && tr.session.TranscodingOffset > 0 {
		if skip, start, ok := tr.m.growingRestartOffset(tr.ctx, tr.session); ok {
			tr.growingSkip, tr.growingStart = skip, start
		} else {
			tr.followInput = false
			tr.session.mu.Lock()
			tr.session.SourceGrowing = false
			tr.session.mu.Unlock()
			log.Printf("[hls] session %s: no file offset for segment %d; this run does not follow the file", tr.session.ID, tr.session.SegmentStartNumber)
		}
	}

	return false
}
