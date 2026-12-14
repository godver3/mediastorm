package handlers

import (
	"log"
	"novastream/services/castcaps"
	"strconv"
	"strings"
	"time"
)

func castSegmentRestartPlan(session *HLSSession, requestedSegment, highestAvailable int) (castSegmentRestart, bool) {
	if session == nil || !session.usesStableTimeline() || requestedSegment < 0 {
		return castSegmentRestart{}, false
	}

	session.mu.RLock()
	startOffset := session.StartOffset
	duration := session.Duration
	currentStart := session.SegmentStartNumber
	lastServed := session.LastSegmentServed
	completed := session.Completed
	session.mu.RUnlock()
	// On a growing copy timeline the run leaves the last segment of its cut
	// list open. Once the index knows where that segment ends, it and every
	// later segment need a run with the longer list: from that segment when
	// the request is close to it, else from the requested one.
	if tail, open := session.growingCopyTail(); open && requestedSegment >= tail {
		restartAt := requestedSegment
		if requestedSegment-tail <= castOnDemandLeadSegments {
			restartAt = tail
		}
		start, ok := session.stableCopySegmentStart(restartAt)
		if !ok {
			return castSegmentRestart{}, false
		}
		return castSegmentRestart{SegmentStartNumber: restartAt, TranscodingOffset: start, OutputTimestampOffset: start}, true
	}
	// A stable copy run never goes backwards: a segment before the current
	// run's start (e.g. one left half-written by a killed run) needs a
	// restart, and so does one below the highest file on disk, which the run
	// has already passed (it was cleaned up, or never completed).
	behindRun := session.usesStableCopyTimeline() &&
		(requestedSegment < currentStart || requestedSegment < highestAvailable)

	// Let the current FFmpeg run satisfy nearby requests. This covers startup
	// requests and the receiver's normal small amount of read-ahead.
	if !behindRun && !completed &&
		requestedSegment >= currentStart &&
		requestedSegment <= currentStart+castOnDemandLeadSegments {
		return castSegmentRestart{}, false
	}
	if !behindRun && !completed &&
		requestedSegment > highestAvailable &&
		requestedSegment <= highestAvailable+castOnDemandLeadSegments {
		return castSegmentRestart{}, false
	}
	if !behindRun && !completed &&
		lastServed >= 0 &&
		requestedSegment > lastServed &&
		requestedSegment <= lastServed+castOnDemandLeadSegments {
		return castSegmentRestart{}, false
	}

	timelineOffset := float64(requestedSegment) * hlsSegmentDuration
	transcodingOffset := startOffset + timelineOffset
	if session.usesStableCopyTimeline() {
		// Copy timelines start at 0 and cut at indexed keyframes; FFmpeg keeps
		// source timestamps (-copyts), so no output offset is applied.
		segmentStart, ok := session.stableCopySegmentStart(requestedSegment)
		if !ok {
			return castSegmentRestart{}, false
		}
		timelineOffset, transcodingOffset = segmentStart, segmentStart
	}
	if duration > 0 && transcodingOffset >= duration {
		return castSegmentRestart{}, false
	}

	return castSegmentRestart{
		SegmentStartNumber:    requestedSegment,
		TranscodingOffset:     transcodingOffset,
		OutputTimestampOffset: timelineOffset,
	}, true
}

func isTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "subrip", "srt", "ass", "ssa",
		"webvtt", "vtt", "mov_text", "text",
		"ttml", "sami", "microdvd", "jacosub",
		"mpl2", "pjs", "realtext", "stl",
		"subviewer", "subviewer1", "vplayer":
		return true
	default:
		return false
	}
}

func isBrowserCopyCompatibleVideo(probe *UnifiedProbeResult) bool {
	if probe == nil {
		return false
	}

	codec := strings.ToLower(strings.TrimSpace(probe.VideoCodec))
	switch codec {
	case "h264", "avc", "avc1":
	default:
		return false
	}

	pixFmt := strings.ToLower(strings.TrimSpace(probe.VideoPixFmt))
	if pixFmt != "" && pixFmt != "yuv420p" {
		return false
	}

	profile := strings.ToLower(strings.TrimSpace(probe.VideoProfile))
	if strings.Contains(profile, "10") || strings.Contains(profile, "4:2:2") || strings.Contains(profile, "4:4:4") {
		return false
	}

	return true
}

func parseVideoFrameRate(value string) (float64, bool) {
	value = strings.TrimSpace(value)
	if value == "" || value == "0/0" {
		return 0, false
	}
	numeratorText, denominatorText, hasDenominator := strings.Cut(value, "/")
	numerator, err := strconv.ParseFloat(numeratorText, 64)
	if err != nil || numerator <= 0 {
		return 0, false
	}
	if !hasDenominator {
		return numerator, true
	}
	denominator, err := strconv.ParseFloat(denominatorText, 64)
	if err != nil || denominator <= 0 {
		return 0, false
	}
	return numerator / denominator, true
}

const (
	legacyCastMaxWidth    = 1920
	legacyCastMaxHeight   = 1080
	legacyCastMaxLevel    = 41
	legacyCastHDMaxWidth  = 1280
	legacyCastHDMaxHeight = 720
	legacyCastMaxFPSHD    = 60
	legacyCastMaxFPSFull  = 30
)

// isLegacyCastCopyCompatibleVideo enforces the first/second-generation
// Chromecast H.264 envelope: Level 4.1, up to 720p60 or 1080p30.
func isLegacyCastCopyCompatibleVideo(probe *UnifiedProbeResult) bool {
	if !isBrowserCopyCompatibleVideo(probe) || probe.VideoWidth <= 0 || probe.VideoHeight <= 0 || probe.VideoLevel <= 0 {
		return false
	}
	if probe.VideoWidth > legacyCastMaxWidth || probe.VideoHeight > legacyCastMaxHeight || probe.VideoLevel > legacyCastMaxLevel {
		return false
	}
	frameRate, ok := parseVideoFrameRate(probe.AvgFrameRate)
	if !ok {
		return false
	}
	maxFrameRate := float64(legacyCastMaxFPSHD)
	if probe.VideoWidth > legacyCastHDMaxWidth || probe.VideoHeight > legacyCastHDMaxHeight {
		maxFrameRate = float64(legacyCastMaxFPSFull)
	}
	return frameRate <= maxFrameRate+0.01
}

func castVideoMustTranscode(probe *UnifiedProbeResult) bool {
	return !isLegacyCastCopyCompatibleVideo(probe)
}

// canAttemptDirectCastCopyVideo reports whether the source may be sent to a
// receiver without re-encoding the video. The bar is the Cast copy envelope
// (H.264, Level 4.1, 1080p30/720p60), not merely "a codec we understand":
// receivers accept a LOAD for 4K HEVC, fetch a few segments, and then stall
// forever with no error, and second-generation Chromecasts cannot decode HEVC
// at any resolution. Anything outside the envelope belongs on the
// compatibility transcode, which every receiver tested so far plays.
// caps widens this per receiver. Widening uses Allows, not Supports: a model
// prior that says "this panel decodes HEVC" is worth an attempt, and the cost
// of being wrong is one session that falls back. Everything whose failure mode
// is a silent stall with no way back - the fMP4 container choice, AC-3
// passthrough, multichannel AAC - still requires proven support.
func canAttemptDirectCastCopyVideo(probe *UnifiedProbeResult, caps *castcaps.Capabilities) bool {
	if probe == nil || strings.TrimSpace(probe.VideoCodec) == "" || IsIncompatibleVideoCodec(probe.VideoCodec) {
		return false
	}
	if !castVideoMustTranscode(probe) {
		return true
	}
	// Outside the legacy envelope. Widening requires an answer about the
	// specific thing being asked for, not merely about the container:
	// VariantFMP4 is an H.264 variant and says nothing about HEVC decode. An
	// unidentified receiver has neither, so it stays inside the envelope.
	if !caps.Allows(castcaps.VariantFMP4) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(probe.VideoCodec)) {
	case "hevc", "h265", "hev1", "hvc1":
		return caps.Allows(castcaps.VariantHEVCFMP4)
	default:
		// H.264 above the legacy box (4K, high level, 1080p60). No variant
		// measures resolution, so this stays on the safe transcode.
		return false
	}
}

func (session *HLSSession) disableUnsafeDirectCast(caps *castcaps.Capabilities) bool {
	if session == nil || !session.CastMode || !session.DirectCastMode || canAttemptDirectCastCopyVideo(session.ProbeData, caps) {
		return false
	}
	log.Printf("[hls] session %s: cast direct video is outside the receiver copy envelope; falling back to deterministic H.264 compatibility transcode", session.ID)
	session.DirectCastMode = false
	if isDirectCastTarget(session.PlaybackTarget, "") {
		session.PlaybackTarget = "web"
	}
	return true
}

func isDirectCastTarget(playbackTarget, castProfile string) bool {
	switch strings.ToLower(strings.TrimSpace(castProfile)) {
	case "direct":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(playbackTarget)) {
	case "cast-direct", "direct-cast":
		return true
	default:
		return false
	}
}

func (session *HLSSession) usesStableCastTimeline() bool {
	return session != nil && session.CastMode && !session.DirectCastMode
}

// legacyCastEncodeLimits returns the compatibility Cast encode box. Sessions
// default to 1080p30 (hardware encoders keep up with a 1080p H.264 re-encode);
// capHeight drops that to 720p after the receiver has proven the link cannot
// sustain 1080p. 720p and smaller sources are allowed 60fps either way, and
// the scale filter never upscales.
func legacyCastEncodeLimits(probe *UnifiedProbeResult, capHeight int) (maxWidth, maxHeight, maxFPS int) {
	maxWidth, maxHeight, maxFPS = legacyCastMaxWidth, legacyCastMaxHeight, legacyCastMaxFPSFull
	if capHeight > 0 && capHeight <= legacyCastHDMaxHeight {
		maxWidth, maxHeight = legacyCastHDMaxWidth, legacyCastHDMaxHeight
	}
	if probe == nil {
		return maxWidth, maxHeight, maxFPS
	}

	if probe.VideoWidth > 0 && probe.VideoWidth <= legacyCastHDMaxWidth &&
		probe.VideoHeight > 0 && probe.VideoHeight <= legacyCastHDMaxHeight {
		maxFPS = legacyCastMaxFPSHD
	}
	return maxWidth, maxHeight, maxFPS
}

// castCanUseMpegTS reports whether a Cast copy path can be muxed into MPEG-TS.
// H.264 is the only Cast video codec that belongs in TS; HEVC/DV need fMP4 and
// only play on receivers that support it anyway.
func castCanUseMpegTS(probe *UnifiedProbeResult) bool {
	if probe == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(probe.VideoCodec)) {
	case "h264", "avc", "avc1":
		return true
	default:
		return false
	}
}

func castPrefersMpegTS(session *HLSSession, caps *castcaps.Capabilities) bool {
	if !castCanUseMpegTS(session.ProbeData) {
		return false
	}
	// Most receivers require MPEG-TS. We only trust fMP4 if the capability probe
	// ran and explicitly confirmed it works on this device.
	return !caps.Supports(castcaps.VariantFMP4)
}

// selectedAudioStream returns the audio track this session will actually send.
// A negative index means "whatever ffmpeg maps first", which is stream 0.
func selectedAudioStream(audioStreams []audioStreamInfo, audioTrackIndex int) (audioStreamInfo, bool) {
	if len(audioStreams) == 0 {
		return audioStreamInfo{}, false
	}
	if audioTrackIndex >= 0 {
		for _, stream := range audioStreams {
			if stream.Index == audioTrackIndex {
				return stream, true
			}
		}
	}
	return audioStreams[0], true
}

// defaultAudioStream returns the audio stream startTranscoding maps when no
// track is selected (or the selected one is missing): with TrueHD next to a
// compatible track, the first compatible non-commentary stream (then any
// compatible one); otherwise the first audio stream ("-map 0:a:0").
func defaultAudioStream(audioStreams []audioStreamInfo, hasTrueHD, hasCompatibleAudio bool) (audioStreamInfo, bool) {
	if len(audioStreams) == 0 {
		return audioStreamInfo{}, false
	}
	if !hasTrueHD || !hasCompatibleAudio {
		return audioStreams[0], true
	}
	compatible := map[string]bool{"aac": true, "ac3": true, "eac3": true, "mp3": true}
	for _, commentaryToo := range []bool{false, true} {
		for _, stream := range audioStreams {
			if compatible[stream.Codec] && (commentaryToo || !isHLSCommentaryTrack(stream.Title)) {
				return stream, true
			}
		}
	}
	return audioStreamInfo{}, false
}

// mappedAudioStream returns the audio stream startTranscoding maps: the
// selected track when it exists, else defaultAudioStream.
func mappedAudioStream(audioStreams []audioStreamInfo, audioTrackIndex int, hasTrueHD, hasCompatibleAudio bool) (audioStreamInfo, bool) {
	if audioTrackIndex >= 0 {
		for _, stream := range audioStreams {
			if stream.Index == audioTrackIndex {
				return stream, true
			}
		}
	}
	return defaultAudioStream(audioStreams, hasTrueHD, hasCompatibleAudio)
}

// directCastAudioNeedsAAC reports whether a direct Cast session must re-encode
// its audio. Direct copy exists to skip the *video* re-encode; Dolby audio is
// the most common reason a receiver accepts the load and then never starts
// playing (TV-integrated receivers frequently cannot decode AC-3/E-AC-3), and
// re-encoding audio alone is cheap. Multichannel AAC keeps surround intact.
func directCastAudioNeedsAAC(audioStreams []audioStreamInfo, audioTrackIndex int) bool {
	selected, ok := selectedAudioStream(audioStreams, audioTrackIndex)
	if !ok {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(selected.Codec), "aac")
}

func isSelectedAudioDolby(audioStreams []audioStreamInfo, audioTrackIndex int) bool {
	selected, ok := selectedAudioStream(audioStreams, audioTrackIndex)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(selected.Codec)) {
	case "ac3", "ac-3", "eac3", "eac-3":
		return true
	default:
		return false
	}
}

const (
	// A 2s segment must arrive in well under 2s or the receiver's buffer drains.
	// Serves slower than this fraction of real time count as a slow link.
	castSlowServeFraction = 0.7
	// Consecutive slow serves before dropping the ladder. Single slow segments
	// are normal (CDN hiccups, seeks); a streak is a sustained-bandwidth verdict.
	castSlowServeStreak = 3
	// Ignore the first segments of a run: startup fetches overlap the sender's
	// warm-up and say nothing about steady-state bandwidth.
	castSlowServeWarmupSegments = 4
)

// castShouldDropToFallbackHeight reports whether a served segment pushes a
// compatibility Cast session over the slow-link threshold. slowStreak is the
// count including this serve.
func castShouldDropToFallbackHeight(slowStreak int, currentCapHeight int) bool {
	return slowStreak >= castSlowServeStreak && currentCapHeight != legacyCastHDMaxHeight
}

// castServeIsSlow reports whether one segment took so long to deliver that the
// receiver cannot stay ahead at the current bitrate.
func castServeIsSlow(serveDuration time.Duration, segmentBytes int64) bool {
	if segmentBytes <= 0 || serveDuration <= 0 {
		return false
	}
	return serveDuration.Seconds() > hlsSegmentDuration*castSlowServeFraction
}

type castAudioEnvelope struct {
	castSafe          bool
	allowMultichannel bool
}

// sessionCastAudioEnvelope picks channel policy for this session:
// web/browser always stereo (MSE), Cast stereo unless the receiver is known to
// accept multichannel AAC, native/default keeps 5.1.
func sessionCastAudioEnvelope(session *HLSSession, caps *castcaps.Capabilities) castAudioEnvelope {
	if session == nil {
		return castAudioEnvelope{allowMultichannel: true}
	}
	if isWebBrowserPlaybackTarget(session.PlaybackTarget) {
		return castAudioEnvelope{castSafe: false, allowMultichannel: false}
	}
	if session.CastMode {
		allow := caps != nil && caps.Supports(castcaps.VariantTSAACMultichannel)
		return castAudioEnvelope{castSafe: true, allowMultichannel: allow}
	}
	return castAudioEnvelope{castSafe: false, allowMultichannel: true}
}

// appendAACTranscodeArgs writes the AAC encode options including aresample for
// TrueHD/DTS timing and optional web mid-file PTS reset. env.castSafe enforces
// AAC-LC for Cast. Multichannel drops to stereo when env.allowMultichannel is
// false (web MSE, or Cast receivers that reject 5.1 AAC).
// ptsFilters enables first_pts/asetpts for mid-file web A/V without same-pass VTT.
func appendAACTranscodeArgs(args []string, streamSpecifier string, env castAudioEnvelope, playbackTarget string, transcodingOffset float64, ptsFilters bool) []string {
	option := func(name string) string { return name + streamSpecifier }
	channels := castAACChannels(env)
	layout := "5.1"
	if channels == 2 {
		layout = "stereo"
	}
	af := hlsAudioResampleFilter(playbackTarget, transcodingOffset, ptsFilters)
	args = append(args, "-af", af)
	args = append(args,
		option("-c:a"), "aac",
		option("-ac:a"), strconv.Itoa(channels),
		option("-ar:a"), "48000",
		option("-channel_layout:a"), layout,
		option("-b:a"), "192k",
	)
	if env.castSafe {
		args = append(args, option("-profile:a"), "aac_low")
	}
	return args
}
