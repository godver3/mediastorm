package handlers

import (
	"context"
	"log"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
	"novastream/services/trackselect"
)

// completePrequeue takes a resolved stream to ready: it probes the file, picks the audio and
// subtitle tracks, starts HLS where the stream needs it and marks the entry ready.
func (h *PrequeueHandler) completePrequeue(ctx context.Context, prequeueID, titleID, userID, clientID string, startOffset float64, skipHLS bool, workerStart, resolveStart time.Time, choice prequeueResolutionChoice) {
	resolution := choice.resolution
	selectedResult := choice.selectedResult
	selectedResultIndex := choice.selectedResultIndex
	cachedProbeResult := choice.probeResult
	cachedMetadataResult := choice.metadataResult
	log.Printf("[prequeue] TIMING: resolution complete (resolve took: %v, total elapsed: %v)", time.Since(resolveStart), time.Since(workerStart))

	// Update with resolution
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.Status = playback.PrequeueStatusProbing
		e.ProgressStage = "analyzing_media"
		e.ProgressDetail = ""
		e.ProgressCurrent = 0
		e.ProgressTotal = 0
		e.StreamPath = resolution.WebDAVPath
		e.DebridProvider = resolution.DebridProvider
		if selectedResult != nil {
			e.ServiceType = string(selectedResult.ServiceType)
		}
		e.FileSize = resolution.FileSize
		if e.FileSize == 0 && selectedResult != nil && selectedResult.SizeBytes > 0 {
			e.FileSize = selectedResult.SizeBytes
		}
		e.HealthStatus = resolution.HealthStatus
		// Store magnet link for re-adding expired torrents after restart
		if selectedResult != nil && strings.HasPrefix(strings.ToLower(selectedResult.Link), "magnet:") {
			e.MagnetLink = selectedResult.Link
		}
		// Copy passthrough format data from AIOStreams results
		if selectedResult != nil && selectedResult.Attributes["passthrough_format"] == "true" {
			e.PassthroughName = selectedResult.Attributes["raw_name"]
			e.PassthroughDescription = selectedResult.Attributes["raw_description"]
		}
		// Copy parsed metadata attributes for badge display
		if selectedResult != nil && len(selectedResult.Attributes) > 0 {
			e.ResultAttributes = selectedResult.Attributes
		}
		if selectedResult != nil {
			resultCopy := *selectedResult
			e.SelectedResult = &resultCopy
			e.SelectedResultIndex = selectedResultIndex
		}
		if len(choice.migrationCandidates) > 0 {
			e.MigrationCandidates = append([]models.NZBResult(nil), choice.migrationCandidates...)
		}
	})

	if selectedResult != nil {
		if entry, ok := h.store.Get(prequeueID); ok && entry != nil {
			h.releaseContinuity.recordAndLog("prequeue pick", titleID, userID, entry.MediaType, selectedResult, entry.CreatedAt)
		}
	}

	// Tag the latency sample with the exact release so benchmark runs can be
	// compared per release (a different release = a different measurement).
	if h.latencyTracker != nil && selectedResult != nil {
		h.latencyTracker.NotePrequeueRelease(prequeueID, selectedResult.Title)
	}

	// Select audio/subtitle tracks based on user preferences
	selectedAudioTrack := -1
	selectedSubtitleTrack := -1
	probeStart := time.Now()

	if h.metadataProber != nil && h.userSettingsSvc != nil {
		h.updatePrequeueProgress(prequeueID, "selecting_tracks", "", 0, 0)
		log.Printf("[prequeue] TIMING: starting probe/track selection (elapsed: %v)", time.Since(workerStart))
		// Effective track preferences: global < profile < client < per-title.
		trackTitleID := titleID
		if entry, ok := h.store.Get(prequeueID); ok && entry != nil && entry.TitleID != "" {
			trackTitleID = entry.TitleID
		}
		trackPrefs := h.trackPreferenceResolver().Resolve(userID, clientID, trackTitleID)
		log.Printf("[prequeue] Effective track preferences: audioLang=%q, allowedTrackLanguages=%v, subLang=%q, subMode=%q",
			trackPrefs.AudioLanguage, trackPrefs.AllowedLanguages, trackPrefs.SubtitleLanguage, trackPrefs.SubtitleMode)

		// Use combined prober if available (single ffprobe call), otherwise fall back to separate probes
		var audioStreams []AudioStreamInfo
		var subtitleStreams []SubtitleStreamInfo
		var hasDV, hasHDR10 bool
		var hasTrueHD, hasCompatibleAudio bool
		var dvProfile string
		var dvConfiguration *models.DolbyVisionConfiguration
		var avgFrameRate string
		var videoCodec, videoPixFmt, videoProfile string
		var hasHLG bool

		// Reuse cached probe result if we already probed during DV check
		var duration float64
		if cachedProbeResult != nil {
			audioStreams = cachedProbeResult.AudioStreams
			subtitleStreams = cachedProbeResult.SubtitleStreams
			hasDV = cachedProbeResult.HasDolbyVision
			hasHDR10 = cachedProbeResult.HasHDR10
			dvProfile = cachedProbeResult.DolbyVisionProfile
			dvConfiguration = cachedProbeResult.DolbyVisionConfiguration
			hasTrueHD = cachedProbeResult.HasTrueHD
			videoCodec, videoPixFmt, videoProfile = cachedProbeResult.VideoCodec, cachedProbeResult.VideoPixFmt, cachedProbeResult.VideoProfile
			hasHLG = cachedProbeResult.HasHLG
			hasCompatibleAudio = cachedProbeResult.HasCompatibleAudio
			duration = cachedProbeResult.Duration
			avgFrameRate = cachedProbeResult.AvgFrameRate
			log.Printf("[prequeue] Using cached probe result: DV=%v HDR10=%v TrueHD=%v compatAudio=%v audioStreams=%d subStreams=%d duration=%.2fs",
				hasDV, hasHDR10, hasTrueHD, hasCompatibleAudio, len(audioStreams), len(subtitleStreams), duration)
		} else if cachedMetadataResult != nil {
			audioStreams = cachedMetadataResult.AudioStreams
			subtitleStreams = cachedMetadataResult.SubtitleStreams
			log.Printf("[prequeue] Using cached metadata probe result: audioStreams=%d subStreams=%d", len(audioStreams), len(subtitleStreams))
		} else if h.fullProber != nil {
			// Single ffprobe call for both HDR detection and track metadata
			fullResult, err := h.fullProber.ProbeVideoFull(ctx, resolution.WebDAVPath)
			if err != nil {
				log.Printf("[prequeue] Unified probe failed (non-fatal): %v", err)
			} else if fullResult != nil {
				audioStreams = fullResult.AudioStreams
				subtitleStreams = fullResult.SubtitleStreams
				hasDV = fullResult.HasDolbyVision
				hasHDR10 = fullResult.HasHDR10
				dvProfile = fullResult.DolbyVisionProfile
				dvConfiguration = fullResult.DolbyVisionConfiguration
				hasTrueHD = fullResult.HasTrueHD
				videoCodec, videoPixFmt, videoProfile = fullResult.VideoCodec, fullResult.VideoPixFmt, fullResult.VideoProfile
				hasHLG = fullResult.HasHLG
				hasCompatibleAudio = fullResult.HasCompatibleAudio
				duration = fullResult.Duration
				avgFrameRate = fullResult.AvgFrameRate
				log.Printf("[prequeue] Unified probe: DV=%v HDR10=%v TrueHD=%v compatAudio=%v audioStreams=%d subStreams=%d duration=%.2fs",
					hasDV, hasHDR10, hasTrueHD, hasCompatibleAudio, len(audioStreams), len(subtitleStreams), duration)
			}
		} else {
			// Fallback: separate probes (legacy path)
			if h.metadataProber != nil {
				metadata, err := h.metadataProber.ProbeVideoMetadata(ctx, resolution.WebDAVPath)
				if err != nil {
					log.Printf("[prequeue] Metadata probe failed (non-fatal): %v", err)
				} else if metadata != nil {
					audioStreams = metadata.AudioStreams
					subtitleStreams = metadata.SubtitleStreams
				}
			}
			if h.videoProber != nil {
				probeResult, err := h.videoProber.ProbeVideoPath(ctx, resolution.WebDAVPath)
				if err != nil {
					log.Printf("[prequeue] Video probe failed (non-fatal): %v", err)
				} else if probeResult != nil {
					hasDV = probeResult.HasDolbyVision
					hasHDR10 = probeResult.HasHDR10
					dvProfile = probeResult.DolbyVisionProfile
					dvConfiguration = probeResult.DolbyVisionConfiguration
				}
			}
		}

		// Process track selection using probe results (shared with manual resolve)
		var trackSelection *models.TrackSelection
		if len(audioStreams) > 0 || len(subtitleStreams) > 0 {
			for i, stream := range audioStreams {
				log.Printf("[prequeue] Audio stream[%d]: index=%d codec=%q lang=%q title=%q", i, stream.Index, stream.Codec, stream.Language, stream.Title)
			}
			trackSelection = trackselect.Select(audioStreams, subtitleStreams, trackPrefs)
			selectedAudioTrack = trackSelection.AudioStreamIndex()
			selectedSubtitleTrack = trackSelection.SubtitleStreamIndex()
			log.Printf("[prequeue] Selected tracks: audio=%d subtitle=%d (audioLang=%q subLang=%q subMode=%s)",
				selectedAudioTrack, selectedSubtitleTrack, trackPrefs.AudioLanguage, trackPrefs.SubtitleLanguage, trackPrefs.SubtitleMode)
		}

		// Store selected tracks and duration
		h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
			e.SelectedAudioTrack = selectedAudioTrack
			e.SelectedSubtitleTrack = selectedSubtitleTrack
			e.TrackSelection = trackSelection
			if duration > 0 {
				e.Duration = duration
			}
			e.FrameRate = avgFrameRate
		})

		// Store audio/subtitle track info for UI display
		if len(audioStreams) > 0 || len(subtitleStreams) > 0 {
			audioTracks := playbackAudioTracksFromStreams(audioStreams)
			subtitleTracks := playbackSubtitleTracksFromStreams(subtitleStreams)

			h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
				e.AudioTracks = audioTracks
				e.SubtitleTracks = subtitleTracks
			})
			log.Printf("[prequeue] Stored %d audio tracks and %d subtitle tracks for UI display", len(audioTracks), len(subtitleTracks))
		}

		// Handle HDR content or incompatible audio (TrueHD, DTS, etc.)
		// When TrueHD/DTS is present, we need transmux to exclude those tracks even if compatible audio exists
		// This is because the player may still encounter the incompatible codec in the container
		needsAudioTranscode := hasTrueHD // Always transcode if TrueHD/DTS present
		needsHLS := hasDV || hasHDR10 || needsAudioTranscode

		// Always store HDR detection results so the frontend can display correct badges,
		// regardless of whether HLS is needed (native clients skip HLS but still need HDR info)
		h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
			e.HasDolbyVision = hasDV
			e.HasHDR10 = hasHDR10
			e.DolbyVisionProfile = dvProfile
			e.DolbyVisionConfiguration = dvConfiguration
			e.NeedsAudioTranscode = needsAudioTranscode
			e.VideoCodec, e.VideoPixFmt, e.VideoProfile = videoCodec, videoPixFmt, videoProfile
			e.HasHLG = hasHLG
		})

		if skipHLS {
			log.Printf("[prequeue] Skipping HLS session creation (native client)")
			needsHLS = false
		}
		if needsHLS {

			reason := "unknown"
			if hasDV {
				reason = "Dolby Vision"
			} else if hasHDR10 {
				reason = "HDR10"
			} else if hasTrueHD {
				if hasCompatibleAudio {
					reason = "TrueHD/DTS present (using compatible track, excluding TrueHD)"
				} else {
					reason = "TrueHD/DTS audio transcoding to AAC"
				}
			}
			log.Printf("[prequeue] TIMING: probe complete (probe took: %v, total elapsed: %v)", time.Since(probeStart), time.Since(workerStart))
			log.Printf("[prequeue] Creating HLS session for: %s", reason)
			h.updatePrequeueProgress(prequeueID, "preparing_playback", reason, 0, 0)

			hlsStart := time.Now()
			// Create HLS session for HDR content or incompatible audio
			if h.hlsCreator != nil {
				// Get prequeue reason to determine HLS startup timeout behavior
				prequeueType := "details" // default
				if entry, ok := h.store.Get(prequeueID); ok && entry.Reason != "" {
					prequeueType = entry.Reason
				}

				hlsResult, err := h.hlsCreator.CreateHLSSession(
					ctx,
					resolution.WebDAVPath,
					hasDV,
					dvProfile,
					hasHDR10,
					selectedAudioTrack,
					selectedSubtitleTrack,
					userID,
					startOffset,
					prequeueType, // "details" or "next_episode" - affects startup timeout
				)
				if err != nil {
					log.Printf("[prequeue] HLS session creation failed (non-fatal): %v", err)
				} else if hlsResult != nil {
					h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
						e.HLSSessionID = hlsResult.SessionID
						e.HLSPlaylistURL = hlsResult.PlaylistURL
					})
					if h.hlsCreator != nil {
						h.hlsCreator.LinkHLSSessionPrequeue(hlsResult.SessionID, prequeueID)
					}
					log.Printf("[prequeue] TIMING: HLS session created: %s (HLS took: %v, total elapsed: %v)", hlsResult.SessionID, time.Since(hlsStart), time.Since(workerStart))
				}
			}
		}
		// Note: Subtitle tracks for lazy extraction are already stored above for UI display
	}

	// Mark as ready
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) {
		e.Status = playback.PrequeueStatusReady
		e.ProgressStage = "ready"
		e.ProgressDetail = ""
		e.ProgressCurrent = 0
		e.ProgressTotal = 0
	})
	h.latencyTracker.NotePrequeueReady(prequeueID)
	if h.prewarmSvc != nil {
		h.prewarmSvc.UpdateFromPrequeue(prequeueID)
	}

	log.Printf("[prequeue] TIMING: Prequeue %s is ready (TOTAL: %v)", prequeueID, time.Since(workerStart))
}

// prequeueResolutionRaceWidth bounds how many prequeue candidates are resolved
// concurrently during the resolution phase. The source-aware scheduler keeps
// one slot available for the peer service while it may still produce work, so
// up to seven candidates from a first-ready source run until both sources are
// represented; all eight slots can then be used concurrently.
const prequeueResolutionRaceWidth = 8

func prequeueResolutionWidth(concurrent bool) int {
	if concurrent {
		return prequeueResolutionRaceWidth
	}
	return 1
}

// These fallbacks mirror StreamingSettings defaults for handlers constructed
// without a config manager. They only affect concurrent resolution; the default
// ResolveFirstReadySource=false path remains ranked and sequential.
const (
	prequeueResolutionSettleWindowDefault = 250
	prequeueResolutionEndRaceEarlyDefault = true
)

// prequeueCandidateProcessor resolves and validates one prequeue candidate.
// accepted is the fully validated candidate (playable + policy-ok);
// deprioritized is a candidate that passed resolution/probing but was
// deprioritized by the unknown-track policy (usable only as a last resort);
// err reports why the candidate cannot be used (nil for accepted, deprioritized
// or silently skipped candidates).
type prequeueCandidateProcessor func(ctx context.Context, index int, candidate models.NZBResult) (accepted, deprioritized *candidateResolution, err error)

// candidateResolution is the outcome of resolving one prequeue candidate.
type candidateResolution struct {
	result         models.NZBResult
	index          int
	bucket         int
	resolution     *models.PlaybackResolution
	probeResult    *VideoFullResult
	metadataResult *VideoMetadataResult
	// migrationSnapshot is a snapshot of the candidates fed so far taken at
	// accept/deprioritize time, so the worker's MigrationCandidates copy never
	// races with a still-aborting loser or a still-feeding source.
	migrationSnapshot []models.NZBResult
	// putBack marks a deprioritized candidate whose video the client would
	// get transcoded (Avoid Video Transcoding); the race bounds how many it
	// collects (raceConfig).
	putBack bool
}

// prequeueResolutionChoice is what the resolution phase selected; it mirrors the
// variables the serial loop used to feed the rest of the worker.
type prequeueResolutionChoice struct {
	resolution          *models.PlaybackResolution
	selectedResult      *models.NZBResult
	selectedResultIndex int
	probeResult         *VideoFullResult
	metadataResult      *VideoMetadataResult
	// migrationCandidates is the snapshot to persist for later stream adoption
	// (AdoptMigration). Non-nil on every successful resolution.
	migrationCandidates []models.NZBResult
}

// prequeueResolutionOptions configures the resolution phase.
type prequeueResolutionOptions struct {
	mediaType     string
	targetEpisode *models.EpisodeReference
	// runtimeMinutes is the movie's listed runtime (0 when unknown); episodes
	// use targetEpisode.RuntimeMinutes.
	runtimeMinutes         int
	userID                 string
	hdrDVPolicy            models.HDRDVPolicy
	unknownTrackPolicy     string
	needsDVCheck           bool
	needsUnknownTrackCheck bool
	concurrent             bool
	workerStart            time.Time
	// copyVideo: candidates whose video the client would get transcoded are
	// skipped (strict) or put back as a fallback.
	copyVideo copyVideoPolicy
}

// prequeueCandidateSource yields candidates to the resolution race in feed
// order. The race owns the source: at any time exactly one goroutine consumes
// Next (the race's dispenser), so implementations need no read-side locking.
//
// Two shapes cover both resolution modes:
//   - sliceCandidateSource: a fixed, already-final ranked list (tests and
//     derived callers).
//   - streamCandidateSource: candidates arrive as each search source completes,
//     so the race can begin resolving the first-ready source's
//     candidates while other sources are still feeding.
//
// Total reports how many candidates have been fed so far (a slice never grows;
// a stream grows as its feeder publishes). Snapshot returns a copy of everything
// fed so far, for the migration candidate list persisted on the winning
// prequeue entry.
type prequeueCandidateSource interface {
	Next(ctx context.Context) (idx int, candidate models.NZBResult, ok bool)
	Total() int
	Snapshot() []models.NZBResult
}

type prequeueBucketSource interface {
	bucket(index int) int
}

func prequeueCandidateBucket(src prequeueCandidateSource, index int) int {
	if bucketed, ok := src.(prequeueBucketSource); ok {
		return bucketed.bucket(index)
	}
	return 0
}

// streamedCandidate is one candidate handed to the race alongside its 0-based
// feed index (used for the in-flight progress window and fallback ordering).
type streamedCandidate struct {
	idx    int
	cand   models.NZBResult
	bucket int
}

// prequeueRankedCandidate carries the Result Order bucket used only by the
// concurrent prequeue race. Bucket zero is the most preferred cohort. Service
// Priority is intentionally excluded when these buckets are assigned.
type prequeueRankedCandidate struct {
	result models.NZBResult
	bucket int
}

// sliceCandidateSource serves a fixed candidate list in order, preserving
// ranking for the prequeue's derived/tests callers.
type sliceCandidateSource struct {
	ch  chan streamedCandidate
	n   int
	all []models.NZBResult
}
