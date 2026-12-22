package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"novastream/services/castcaps"
	"novastream/services/profileunlock"
	"os"
	"strings"
	"sync"
	"time"

	"novastream/services/streaming"
)

// castAACChannels mirrors the channel count appendAACTranscodeArgs writes, so
// the capability fingerprint describes the same audio the receiver is handed.
func castAACChannels(env castAudioEnvelope) int {
	if !env.allowMultichannel {
		return 2
	}
	return 6
}

// copiesOtherThanHEVC: video transcoding is disabled and the copied video is not HEVC (AV1, VP9
// HDR), which takes neither the hvc1/dvh1 tag nor hevc_metadata.
func copiesOtherThanHEVC(session *HLSSession, needsVideoTranscode bool, videoCodec string) bool {
	if !session.NoVideoEncode || needsVideoTranscode {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(videoCodec)) {
	case "hevc", "h265", "hev1", "hvc1", "":
		return false
	}
	return true
}

func hlsWebVideoWillTranscode(playbackTarget string, probe *UnifiedProbeResult) bool {
	if probe != nil && IsIncompatibleVideoCodec(probe.VideoCodec) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(playbackTarget), "web") && !isBrowserCopyCompatibleVideo(probe)
}

// isWebBrowserPlaybackTarget is true for the HTML5/web player (and the "browser"
// alias). Chrome/Edge MSE often fails to decode multi-channel AAC in HLS, so web
// targets must downmix to stereo when we remux/transcode audio. Cast and native
// clients keep 5.1 for AVPlayer / Chromecast layout expectations.
func isWebBrowserPlaybackTarget(playbackTarget string) bool {
	switch strings.ToLower(strings.TrimSpace(playbackTarget)) {
	case "web", "browser":
		return true
	default:
		return false
	}
}

// webSeekTimelineResetNeeded is true when the browser path starts mid-file.
// Input -ss leaves audio/video PTS starting at different offsets (e.g. audio at
// 1.4s, video at 5.9s in segment0) while the HLS playlist advertises ~0.5s —
// Chrome/Edge MSE then buffers forever without canplay. Reset both timelines.
//
// Must be paired with accurate input seek (see useAccurateHLSInputSeek). With
// -noaccurate_seek, A/V can start on different content (video at the prior
// keyframe, audio nearer the request). Independent setpts/asetpts then zeros
// each clock and produces multi-second content desync equal to the GOP gap
// (observed ~10s on long-GOP HEVC BD rips).
func webSeekTimelineResetNeeded(playbackTarget string, transcodingOffset float64) bool {
	return isWebBrowserPlaybackTarget(playbackTarget) && transcodingOffset > 0
}

// useAccurateHLSInputSeek chooses accurate -ss (decode+discard to the exact
// timestamp) instead of -noaccurate_seek (byte-seek to prior keyframe).
// Accurate seek is required whenever we decode/transcode video or reset web
// mid-file PTS, so audio and video share the same content anchor.
func useAccurateHLSInputSeek(playbackTarget string, transcodingOffset float64, videoWillTranscode, subtitleRenditionWanted, stableCastMode bool) bool {
	if videoWillTranscode || subtitleRenditionWanted || stableCastMode {
		return true
	}
	return webSeekTimelineResetNeeded(playbackTarget, transcodingOffset)
}

// webSeekPTSFiltersNeeded is true when mid-file web A/V should independently
// zero clocks via setpts/asetpts. Disabled when a same-pass WebVTT subtitle is
// muxed in this FFmpeg run: those filters shift video/audio relative to the
// demuxer timeline that WebVTT cues still use, which shows up as ~0.5s late
// subtitles after resume/seek. Accurate -ss + start_at_zero + make_zero already
// share one timeline for video, audio, and the synced VTT.
func webSeekPTSFiltersNeeded(playbackTarget string, transcodingOffset float64, webSubtitleRendition bool) bool {
	return webSeekTimelineResetNeeded(playbackTarget, transcodingOffset) && !webSubtitleRendition
}

// hlsAudioResampleFilter returns the -af graph for AAC remux/transcode.
// ptsFilters controls the mid-file setpts/asetpts path (see webSeekPTSFiltersNeeded).
func hlsAudioResampleFilter(playbackTarget string, transcodingOffset float64, ptsFilters bool) string {
	if ptsFilters && webSeekTimelineResetNeeded(playbackTarget, transcodingOffset) {
		// first_pts=0 + asetpts forces a continuous audio clock from t=0 after -ss.
		return "aresample=async=1000:first_pts=0,asetpts=PTS-STARTPTS"
	}
	return "aresample=async=1000"
}

// withWebSeekVideoPTSReset prefixes setpts so the video clock restarts at 0 after -ss.
func withWebSeekVideoPTSReset(filter string) string {
	const reset = "setpts=PTS-STARTPTS"
	if strings.TrimSpace(filter) == "" {
		return reset
	}
	return reset + "," + filter
}

// hlsAACTranscodeArgs returns FFmpeg flags that encode the selected audio to AAC.
// mode "indexed0" writes the first output audio stream as AAC and copies others
// (-c:a:0 / -c:a:1); the default mode encodes a single mapped audio track.
// ptsFilters enables mid-file web asetpts (false when same-pass WebVTT is active).
func hlsAACTranscodeArgs(playbackTarget string, mode string, transcodingOffset float64, ptsFilters bool) []string {
	channels, layout := "6", "5.1"
	if isWebBrowserPlaybackTarget(playbackTarget) {
		channels, layout = "2", "stereo"
	}
	af := hlsAudioResampleFilter(playbackTarget, transcodingOffset, ptsFilters)
	if mode == "indexed0" {
		return []string{
			"-af", af,
			"-c:a:0", "aac", "-ac:a:0", channels, "-ar:a:0", "48000", "-channel_layout:a:0", layout, "-b:a:0", "192k",
			"-c:a:1", "copy",
		}
	}
	return []string{
		"-af", af,
		"-c:a", "aac", "-ac", channels, "-ar", "48000", "-channel_layout", layout, "-b:a", "192k",
	}
}

func hlsAACChannelLayoutLabel(playbackTarget string) string {
	if isWebBrowserPlaybackTarget(playbackTarget) {
		return "stereo"
	}
	return "5.1"
}

func selectedTextSubtitleStream(subtitleStreams []subtitleStreamInfo, trackIndex int) (subtitleStreamInfo, bool) {
	if trackIndex < 0 {
		return subtitleStreamInfo{}, false
	}
	for _, stream := range subtitleStreams {
		if stream.Index == trackIndex && isTextSubtitleCodec(stream.Codec) {
			return stream, true
		}
	}
	return subtitleStreamInfo{}, false
}

func shouldUseAccurateRequestedSeekForWebSubtitle(playbackTarget string, _ *UnifiedProbeResult, subtitleStreams []subtitleStreamInfo, trackIndex int) bool {
	if !strings.EqualFold(strings.TrimSpace(playbackTarget), "web") {
		return false
	}
	if _, ok := selectedTextSubtitleStream(subtitleStreams, trackIndex); !ok {
		return false
	}
	return true
}

func shouldForceWebSubtitleVideoTranscode(playbackTarget string, subtitleStreams []subtitleStreamInfo, trackIndex int, transcodingOffset float64) bool {
	if transcodingOffset <= 0 {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(playbackTarget), "web") {
		return false
	}
	_, ok := selectedTextSubtitleStream(subtitleStreams, trackIndex)
	return ok
}

func shouldPreferRequestedTranscodingOffset(playbackTarget string, probe *UnifiedProbeResult, subtitleStreams []subtitleStreamInfo, trackIndex int) bool {
	if shouldUseAccurateRequestedSeekForWebSubtitle(playbackTarget, probe, subtitleStreams, trackIndex) {
		return true
	}
	return probe == nil && strings.EqualFold(strings.TrimSpace(playbackTarget), "web") && trackIndex >= 0
}

func initialTranscodingOffset(startOffset, probedOffset float64, castMode bool) float64 {
	if castMode {
		// Stable Cast segment numbers are calculated from StartOffset. The Cast
		// path accurately transcodes rather than copying keyframe pre-roll, so
		// segment zero must begin at that exact same anchor.
		return startOffset
	}
	if probedOffset > 0 {
		return probedOffset
	}
	return startOffset
}

func sanitizeHLSLanguage(language string) string {
	trimmed := strings.TrimSpace(language)
	if trimmed == "" {
		return "und"
	}
	return trimmed
}

func sanitizeHLSName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "Subtitles"
	}
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return replacer.Replace(trimmed)
}

func (m *HLSManager) getSessionSubtitleStreams(session *HLSSession) []subtitleStreamInfo {
	if session == nil || session.ProbeData == nil || len(session.ProbeData.SubtitleStreams) == 0 {
		return nil
	}

	streams := make([]subtitleStreamInfo, 0, len(session.ProbeData.SubtitleStreams))
	for _, stream := range session.ProbeData.SubtitleStreams {
		if !isTextSubtitleCodec(stream.Codec) {
			continue
		}
		streams = append(streams, stream)
	}

	return streams
}

func (m *HLSManager) shouldServeMasterPlaylist(session *HLSSession) bool {
	if session != nil && stableCopyNeedsMaster(session) {
		return true
	}
	if session == nil || session.IsLive || !session.CastMode {
		return false
	}
	return len(m.getSessionSubtitleStreams(session)) > 0
}

func (m *HLSManager) buildSessionPlaylistURL(session *HLSSession) string {
	if m.shouldServeMasterPlaylist(session) {
		return fmt.Sprintf("/video/hls/%s/master.m3u8", session.ID)
	}
	return fmt.Sprintf("/video/hls/%s/stream.m3u8", session.ID)
}

// hlsChildAuthQuery is the query string carried from a playlist request to
// the segment, init, subtitle and variant URLs it lists: the auth token and
// any profile unlock tokens. Players such as hls.js on the web player and
// Chromecast receivers fetch those URLs without the original headers, and
// PIN-protected HLS resources check the unlock on every one of them.
func hlsChildAuthQuery(r *http.Request, authToken string) string {
	values := url.Values{}
	if authToken != "" {
		values.Set("token", authToken)
	}
	for _, unlock := range profileunlock.RequestTokens(r) {
		values.Add(profileunlock.QueryParam, unlock)
	}
	return values.Encode()
}

// appendAuthTokenToPlaylist appends authQuery (an encoded query string such
// as hlsChildAuthQuery returns) to every URL the playlist lists.
func appendAuthTokenToPlaylist(content string, authQuery string) string {
	if authQuery == "" {
		return content
	}

	lines := strings.Split(content, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isHLSMediaURI(trimmed) {
			lines[i] = line + tokenSeparator(line) + authQuery
		} else if strings.Contains(line, "#EXT-X-MAP:URI=") {
			lines[i] = strings.Replace(line, `"init.mp4"`, `"init.mp4?`+authQuery+`"`, 1)
		} else if strings.Contains(line, "URI=") &&
			(strings.Contains(line, ".vtt") || strings.Contains(line, ".webvtt") || strings.Contains(line, ".m3u8")) {
			lines[i] = appendAuthTokenToQuotedURIs(line, authQuery)
		}
	}
	return strings.Join(lines, "\n")
}

func appendSegmentCacheBusterToPlaylist(content string, generation int) string {
	if generation <= 0 {
		return content
	}

	lines := strings.Split(content, "\n")
	cacheParam := fmt.Sprintf("sg=%d", generation)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isHLSMediaURI(trimmed) && isHLSSegmentURI(trimmed) {
			lines[i] = line + tokenSeparator(line) + cacheParam
		} else if strings.Contains(line, "#EXT-X-MAP:URI=") {
			lines[i] = appendCacheBusterToInitMap(line, cacheParam)
		}
	}
	return strings.Join(lines, "\n")
}

func isHLSSegmentURI(line string) bool {
	lower := strings.ToLower(line)
	return strings.Contains(lower, ".ts") || strings.Contains(lower, ".m4s") || strings.Contains(lower, ".mp4")
}

func appendCacheBusterToInitMap(line, cacheParam string) string {
	if strings.Contains(line, `"init.mp4?`) {
		return strings.Replace(line, `"init.mp4?`, `"init.mp4?`+cacheParam+`&`, 1)
	}
	return strings.Replace(line, `"init.mp4"`, `"init.mp4?`+cacheParam+`"`, 1)
}

func isHLSMediaURI(line string) bool {
	if line == "" || strings.HasPrefix(line, "#") {
		return false
	}
	path := line
	if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	return strings.HasSuffix(path, ".ts") ||
		strings.HasSuffix(path, ".m4s") ||
		strings.HasSuffix(path, ".vtt") ||
		strings.HasSuffix(path, ".webvtt") ||
		strings.HasSuffix(path, ".m3u8")
}

func tokenSeparator(uri string) string {
	if strings.Contains(uri, "?") {
		return "&"
	}
	return "?"
}

func appendAuthTokenToQuotedURIs(line string, authQuery string) string {
	for _, ext := range []string{".vtt", ".webvtt", ".m3u8"} {
		searchStart := 0
		for {
			if searchStart >= len(line) {
				break
			}
			idx := strings.Index(line[searchStart:], ext)
			if idx < 0 {
				break
			}
			idx += searchStart
			uriEnd := strings.Index(line[idx:], `"`)
			if uriEnd < 0 {
				break
			}
			uriEnd += idx
			if strings.Contains(line[idx:uriEnd], "token=") || strings.Contains(line[idx:uriEnd], profileunlock.QueryParam+"=") {
				searchStart = uriEnd + 1
				continue
			}
			separator := tokenSeparator(line[idx:uriEnd])
			line = line[:uriEnd] + separator + authQuery + line[uriEnd:]
			searchStart = uriEnd + len(separator) + len(authQuery) + 1
		}
	}
	return line
}

func waitForSubtitleFile(vttPath string, requireCue bool, maxWait time.Duration) (os.FileInfo, []byte, error) {
	deadline := time.Now().Add(maxWait)

	for {
		stat, err := os.Stat(vttPath)
		if err == nil {
			content, readErr := os.ReadFile(vttPath)
			if readErr == nil {
				if !requireCue || strings.Contains(string(content), "-->") {
					return stat, content, nil
				}
			}
		} else if !os.IsNotExist(err) {
			return nil, nil, err
		}

		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	return nil, nil, os.ErrNotExist
}

// HLSManager manages HLS transcoding sessions
type HLSManager struct {
	sessions           map[string]*HLSSession
	mu                 sync.RWMutex
	baseDir            string
	ffmpegPath         string
	ffprobePath        string
	streamer           streaming.Provider
	cleanupDone        chan struct{}
	liveRestartWait    func(ctx context.Context, delay time.Duration) // tests: replaces the pause after a live failure
	localAccessMu      sync.RWMutex
	localWebDAVBaseURL string
	localWebDAVPrefix  string
	configManager      ConfigProvider
	playbackObserver   PlaybackActivityObserver
	// Click→first-frame latency instrumentation (optional; nil in reduced setups)
	latencyTracker *PlaybackLatencyTracker
	// Global probe cache - shared between prequeue (ProbeVideoFull) and HLS (probeAllMetadata)
	probeCache   map[string]*cachedProbeEntry
	probeCacheMu sync.RWMutex

	// Hardware-accelerated encode capabilities. The cache is keyed by the
	// configured preference so WebUI changes apply to the next web session.
	hwAccelMu         sync.Mutex
	hwAccel           HWAccelCaps
	hwAccelPref       string
	hwAccelReady      bool
	hwAccelRetryAfter time.Time

	castCapsMu sync.RWMutex
	castCaps   *castcaps.Store

	// onFailedPath drops ready prequeues pointing at a source found broken
	// (set by the video handler; nil in reduced setups).
	onFailedPath func(path string)
}

// AddPlaybackActivityObserver registers one more consumer of this manager's
// playback activity. See playbackObserverFanout for why there is more than one.
func (m *HLSManager) AddPlaybackActivityObserver(observer PlaybackActivityObserver) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.playbackObserver = addPlaybackObserver(m.playbackObserver, observer)
	m.mu.Unlock()
}

// SetPlaybackLatencyTracker wires the click→first-frame sample sink.
// Safe to call once at startup; nil disables instrumentation.
func (m *HLSManager) SetPlaybackLatencyTracker(t *PlaybackLatencyTracker) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.latencyTracker = t
	m.mu.Unlock()
}
