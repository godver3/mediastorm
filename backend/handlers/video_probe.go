package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/internal/streamheaders"
	"novastream/services/streaming"
)

// ProbeVideo returns lightweight metadata about the requested media without relying on external WebDAV probes.
func (h *VideoHandler) ProbeVideo(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.writeCommonHeaders(w)
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	h.writeCommonHeaders(w)
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")

	filePath := strings.TrimSpace(resolveScopedPlaybackPath(r, r.URL.Query().Get("path")))
	if filePath == "" {
		http.Error(w, "Missing path parameter", http.StatusBadRequest)
		return
	}
	if !h.requireAllowedExternalPath(w, r, filePath) {
		return
	}

	videoTracef("[video] ProbeVideo: received request for path=%q", filePath)

	// Clean the path: remove /webdav/ prefix but preserve the leading slash for NZB paths
	cleanPath := filePath
	if strings.HasPrefix(cleanPath, "/webdav/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/webdav")
	} else if strings.HasPrefix(cleanPath, "webdav/") {
		cleanPath = "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}
	if !h.requireLibraryStreamAccess(w, r, cleanPath) {
		return
	}

	videoTracef("[video] ProbeVideo: after cleaning, path=%q", cleanPath)

	sanitizedPath := cleanPath
	if sanitizedPath == "" {
		sanitizedPath = filePath
	}

	// Check cache first to avoid repeated ffprobe calls during playback
	if cachedResp := h.getCachedMetadata(cleanPath); cachedResp != nil {
		videoTracef("[video] ProbeVideo: using cached metadata for path=%q", cleanPath)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cachedResp)
		return
	}

	// Deduplicate in-flight probes: if another request is already probing this path, wait for it
	doneChan := make(chan struct{})
	if existing, loaded := h.probeInFlight.LoadOrStore(cleanPath, doneChan); loaded {
		// Another probe is in progress - wait for it to complete
		videoTracef("[video] ProbeVideo: waiting for in-flight probe for path=%q", cleanPath)
		existingChan := existing.(chan struct{})
		select {
		case <-existingChan:
			// Probe completed, result should now be in cache
			if cachedResp := h.getCachedMetadata(cleanPath); cachedResp != nil {
				videoTracef("[video] ProbeVideo: using result from completed in-flight probe for path=%q", cleanPath)
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(cachedResp)
				return
			}
			// If not in cache (probe failed?), fall through to probe ourselves
			videoTracef("[video] ProbeVideo: in-flight probe completed but no cache entry, will probe again for path=%q", cleanPath)
		case <-r.Context().Done():
			videoTracef("[video] ProbeVideo: request cancelled while waiting for in-flight probe for path=%q", cleanPath)
			return
		}
	}

	// We're the first request for this path - ensure cleanup when done
	defer func() {
		h.probeInFlight.Delete(cleanPath)
		close(doneChan)
	}()

	// Extract profile info from query params for DV policy check
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		profileID = r.URL.Query().Get("userId")
	}

	// Get clientID from query param or header
	clientID := r.URL.Query().Get("clientId")
	if clientID == "" {
		clientID = r.Header.Get("X-Client-ID")
	}

	// Get preferred audio language for track selection
	preferredAudioLang := r.URL.Query().Get("audioLang")

	var (
		fileSize              int64
		notes                 []string
		remoteHeadUnavailable bool
	)

	// Check if this is an external URL (e.g., from AIOStreams)
	isExternalURL := strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://")

	if isExternalURL {
		videoTracef("[video] ProbeVideo: detected external URL, probing directly: %s", cleanPath)
		probeURL, requestHeaders := streamheaders.Extract(cleanPath)

		// For external URLs, try to get file size via HEAD request
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, probeURL, nil)
		if err == nil {
			headReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
			streamheaders.Apply(headReq.Header, requestHeaders)
			h.applyExternalUsenetWebDAVAuth(headReq)
			headResp, headErr := http.DefaultClient.Do(headReq)
			if headErr == nil {
				defer headResp.Body.Close()
				if headResp.ContentLength > 0 {
					fileSize = headResp.ContentLength
				}
			}
		}

		// Probe directly with ffprobe
		var meta *ffprobeOutput
		if h.ffprobePath != "" {
			if m, err := h.runFFProbeWithHeaders(r.Context(), probeURL, nil, requestHeaders); err == nil && m != nil {
				meta = m
			} else if err != nil {
				videoTracef("[video] ProbeVideo: ffprobe external URL failed: %v", err)
				notes = append(notes, "ffprobe could not derive metadata")
			}
		}

		var response videoMetadataResponse
		if meta != nil {
			plan := determineAudioPlanWithLanguage(meta, false, preferredAudioLang)
			response = composeMetadataResponse(meta, sanitizedPath, plan)
			if response.FileSizeBytes == 0 && fileSize > 0 {
				response.FileSizeBytes = fileSize
			}
		} else {
			response = videoMetadataResponse{
				Path:                  sanitizedPath,
				DurationSeconds:       0,
				FileSizeBytes:         fileSize,
				AudioStreams:          []audioStreamSummary{},
				VideoStreams:          []videoStreamSummary{},
				SubtitleStreams:       []subtitleStreamSummary{},
				AudioStrategy:         string(audioPlanNone),
				SelectedAudioIndex:    -1,
				AudioCopySupported:    false,
				NeedsAudioTranscode:   false,
				SelectedSubtitleIndex: -1,
			}
		}

		if len(notes) > 0 {
			response.Notes = append(response.Notes, notes...)
		}

		// Check DV policy violation before returning
		if violation, dvProfile := h.checkDVPolicyViolation(response, profileID, clientID); violation {
			http.Error(w, fmt.Sprintf("DV_PROFILE_INCOMPATIBLE: profile %s has no HDR fallback layer", dvProfile), http.StatusBadRequest)
			return
		}

		// Cache successful probe results to avoid repeated ffprobe calls
		if meta != nil {
			h.setCachedMetadata(cleanPath, &response)
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			log.Printf("[video] probe encode error for %q: %v", cleanPath, err)
		}
		return
	}

	if h.streamer != nil {
		videoTracef("[video] ProbeVideo: attempting HEAD request for path=%q", cleanPath)
		resp, err := h.streamer.Stream(r.Context(), streaming.Request{
			Path:   cleanPath,
			Method: http.MethodHead,
		})
		if err != nil {
			if errors.Is(err, streaming.ErrNotFound) {
				// Plex and Jellyfin media endpoints can reject HEAD even when the
				// same item is available through GET. Treat HEAD as advisory for
				// those providers and let the ranged ffprobe request verify the item.
				if !isRemoteMediaProviderPath(cleanPath) {
					videoTracef("[video] ProbeVideo: stream not found for path=%q", cleanPath)
					http.Error(w, "stream not found", http.StatusNotFound)
					return
				}
				videoTracef("[video] ProbeVideo: remote library HEAD unavailable for path=%q; falling back to ranged probe", cleanPath)
				remoteHeadUnavailable = true
				notes = append(notes, "provider HEAD unavailable; metadata derived from ranged stream")
			} else if errors.Is(err, streaming.ErrStaleTorrent) {
				videoTracef("[video] ProbeVideo: stale torrent for path=%q", cleanPath)
				http.Error(w, "debrid torrent expired or deleted — please re-resolve", http.StatusGone)
				return
			} else {
				log.Printf("[video] metadata provider head failed for %q: %v", cleanPath, err)
				notes = append(notes, "stream metadata unavailable")
			}
		} else if resp != nil {
			defer resp.Close()
			fileSize = providerResponseTotalSize(resp)
			if fileSize <= 0 {
				fileSize = resp.ContentLength
			}
			if fileSize <= 0 && resp.Headers != nil {
				if raw := resp.Headers.Get("Content-Length"); raw != "" {
					if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
						fileSize = parsed
					}
				}
				if fileSize <= 0 {
					if cr := resp.Headers.Get("Content-Range"); cr != "" {
						fileSize = parseContentRangeTotal(cr)
					}
				}
			}
			if fileSize > 0 {
				h.rangeCache.setTotal(cleanPath, fileSize)
			}
		}
	} else {
		notes = append(notes, "stream provider unavailable; metadata limited")
	}

	// Try to derive rich metadata using ffprobe when available
	var meta *ffprobeOutput
	if h.ffprobePath != "" {
		// Prefer probing via provider to avoid full origin fetch, then fall back to WebDAV URL
		if h.streamer != nil {
			if m, err := h.runFFProbeFromProvider(r.Context(), cleanPath); err == nil && m != nil {
				meta = m
			} else if err != nil && !errors.Is(err, context.Canceled) {
				if remoteHeadUnavailable && errors.Is(err, streaming.ErrNotFound) {
					videoTracef("[video] ProbeVideo: ranged remote library probe confirmed stream not found for path=%q", cleanPath)
					http.Error(w, "stream not found", http.StatusNotFound)
					return
				}
				log.Printf("[video] metadata provider ffprobe failed for %q: %v", cleanPath, err)
			}
		}
	}

	var response videoMetadataResponse
	if meta != nil {
		plan := determineAudioPlanWithLanguage(meta, false, preferredAudioLang)
		response = composeMetadataResponse(meta, sanitizedPath, plan)
		// HEAD/Content-Range reports the real object size. Probes that sample a
		// prefix (or a synthetic ftyp+moov blob) must not win with a tiny size —
		// native players need the full length to range-seek moov-at-end MP4s.
		if fileSize > 0 && (response.FileSizeBytes == 0 || response.FileSizeBytes < fileSize) {
			response.FileSizeBytes = fileSize
		}
	} else {
		if h.ffprobePath == "" {
			notes = append(notes, "ffprobe unavailable on server")
		} else {
			notes = append(notes, "ffprobe could not derive metadata")
		}
		response = videoMetadataResponse{
			Path:                  sanitizedPath,
			DurationSeconds:       0,
			FileSizeBytes:         fileSize,
			AudioStreams:          []audioStreamSummary{},
			VideoStreams:          []videoStreamSummary{},
			SubtitleStreams:       []subtitleStreamSummary{},
			AudioStrategy:         string(audioPlanNone),
			SelectedAudioIndex:    -1,
			AudioCopySupported:    false,
			NeedsAudioTranscode:   false,
			SelectedSubtitleIndex: -1,
		}
	}

	if len(notes) > 0 {
		response.Notes = append(response.Notes, notes...)
	}

	// Check DV policy violation before returning
	if violation, dvProfile := h.checkDVPolicyViolation(response, profileID, clientID); violation {
		http.Error(w, fmt.Sprintf("DV_PROFILE_INCOMPATIBLE: profile %s has no HDR fallback layer", dvProfile), http.StatusBadRequest)
		return
	}

	// Cache successful probe results to avoid repeated ffprobe calls
	if meta != nil {
		h.setCachedMetadata(cleanPath, &response)
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("[video] probe encode error for %q: %v", cleanPath, err)
	}
}

// buildTransmuxPlan produces the default fragmented MP4 plan: video is stream
// copied and only incompatible audio is re-encoded.
func (h *VideoHandler) buildTransmuxPlan(meta *ffprobeOutput, inputSpecifier string, forceAAC bool, fallbackReason string) transmuxPlan {
	audioOff := h.audioTranscodingDisabled()
	if audioOff {
		// Audio transcoding is disabled server-wide: nothing asks for AAC.
		forceAAC = false
	}
	plan := transmuxPlan{
		container: outputFmp4,
		videoMap:  "0:v:0",
		audio: audioPlan{
			mode:   audioPlanFallback,
			reason: fallbackReason,
		},
	}

	if strings.TrimSpace(plan.audio.reason) == "" {
		plan.audio.reason = "ffprobe unavailable; using legacy audio mapping"
	}

	plan.movflags = computeMovflags(plan.audio)
	plan.args = buildLegacyArgs(inputSpecifier, plan.movflags, forceAAC, plan.videoCodec, plan.hasDolbyVision, plan.dolbyVisionProfile)
	if audioOff {
		plan.args = copyTransmuxAudio(plan.args)
	}
	plan.duration = 0

	if meta == nil {
		if forceAAC && plan.audio.mode == audioPlanFallback {
			plan.audio = audioPlan{mode: audioPlanTranscode, reason: "target requires AAC audio"}
		}
		return plan
	}

	plan.usedProbe = true
	if stream := selectPrimaryVideoStream(meta); stream != nil {
		plan.videoMap = fmt.Sprintf("0:%d", stream.Index)
		plan.videoCodec = strings.ToLower(strings.TrimSpace(stream.CodecName))
		// Detect Dolby Vision
		hasDV, dvProfile, _ := detectDolbyVision(stream)
		plan.hasDolbyVision = hasDV
		plan.dolbyVisionProfile = dvProfile
	} else {
		plan.videoMap = "0:v:0"
		plan.videoCodec = ""
	}

	plan.audio = determineAudioPlan(meta, forceAAC)
	if plan.audio.mode == audioPlanTranscode && plan.audio.stream != nil && audioOff {
		// Audio transcoding is disabled server-wide: the track is copied as it is.
		plan.audio = audioPlan{mode: audioPlanCopy, stream: plan.audio.stream, reason: "audio transcoding disabled"}
	}
	plan.movflags = computeMovflags(plan.audio)
	plan.args = buildArgsWithProbe(inputSpecifier, plan.videoMap, plan.audio, textSubtitleMaps(meta), plan.movflags, plan.videoCodec, plan.hasDolbyVision, plan.dolbyVisionProfile)
	if audioOff {
		// Every audio track is copied (a copy plan maps them all): the MP4 muxer
		// takes TrueHD and some other codecs only as experimental.
		plan.args = withOutputOption(plan.args, "-strict", "experimental")
	}
	plan.duration = parseFloat(meta.Format.Duration)
	return plan
}

func selectPrimaryVideoStream(meta *ffprobeOutput) *ffprobeStream {
	if meta == nil {
		return nil
	}
	for i := range meta.Streams {
		stream := &meta.Streams[i]
		if strings.EqualFold(stream.CodecType, "video") {
			return stream
		}
	}
	return nil
}

func determineAudioPlan(meta *ffprobeOutput, forceAAC bool) audioPlan {
	return determineAudioPlanWithLanguage(meta, forceAAC, "")
}
