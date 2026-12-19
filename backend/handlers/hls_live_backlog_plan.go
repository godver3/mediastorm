package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/internal/hlsrelay"
	"novastream/internal/netproxy"
	"novastream/internal/requestsecurity"
)

// planLiveBacklog picks the backlog from the source's video playlist (and audio playlist, if
// separate): the segments before the newest liveBacklogEdgeOverlap, newest first, as long as they
// fit within limit. Audio segments are matched by media sequence; nil when one is missing. Each
// segment expires when the source drops it, less `margin`.
func planLiveBacklog(video, audio hlsMediaPlaylist, separateAudio bool, limit time.Duration, now time.Time, margin time.Duration) []liveBacklogSegment {
	if !video.ok || limit <= 0 || (separateAudio && !audio.ok) {
		return nil
	}
	audioBySequence := map[int]string{}
	for _, seg := range audio.Segments {
		audioBySequence[seg.Sequence] = seg.URI
	}
	end := len(video.Segments) - liveBacklogEdgeOverlap
	if end <= 0 {
		return nil
	}
	start := end
	total := 0.0
	for start > 0 && total+video.Segments[start-1].Duration <= limit.Seconds() {
		start--
		total += video.Segments[start].Duration
	}
	if start == end {
		return nil
	}
	// A segment's age is the source time listed after its start; the source drops it at the
	// window's length.
	sourceWindow := video.duration()
	after := make([]float64, len(video.Segments)+1)
	for i := len(video.Segments) - 1; i >= 0; i-- {
		after[i] = after[i+1] + video.Segments[i].Duration
	}
	out := make([]liveBacklogSegment, 0, end-start)
	for i := start; i < end; i++ {
		seg := video.Segments[i]
		left := time.Duration((sourceWindow-after[i])*float64(time.Second)) - margin
		entry := liveBacklogSegment{
			Sequence:      seg.Sequence,
			VideoURL:      seg.URI,
			Duration:      seg.Duration,
			Discontinuity: i > start && seg.Discontinuity,
			Expires:       now.Add(left),
		}
		if separateAudio {
			uri, ok := audioBySequence[seg.Sequence]
			if !ok {
				return nil
			}
			entry.AudioURL = uri
		}
		out = append(out, entry)
	}
	return out
}

// worthwhileLiveBacklog leaves out the planned segments that would leave the playlist within
// liveBacklogMinListed (the oldest ones) and drops a backlog shorter than
// min(liveBacklogMinDuration, window/2): a source with a short window of its own offers nothing a
// player could rewind into for long.
func worthwhileLiveBacklog(segments []liveBacklogSegment, now time.Time, window time.Duration) []liveBacklogSegment {
	start := 0
	for start < len(segments) && segments[start].Expires.Before(now.Add(liveBacklogMinListed)) {
		start++
	}
	segments = segments[start:]
	if len(segments) > 0 {
		// The first listed entry carries no discontinuity of its own (planLiveBacklog).
		segments[0].Discontinuity = false
	}
	total := 0.0
	for _, seg := range segments {
		total += seg.Duration
	}
	if time.Duration(total*float64(time.Second)) < min(liveBacklogMinDuration, window/2) {
		return nil
	}
	return segments
}

// liveBacklogMargin is how much shorter than the source window the backlog is: the edge segments
// FFmpeg starts with and the expiry margin, so every backlog entry is listed for a while.
func liveBacklogMargin(targetDuration float64) time.Duration {
	return time.Duration(float64(liveBacklogEdgeOverlap)*targetDuration*float64(time.Second)) + 2*liveBacklogExpiryMargin
}

// fetchHLSPlaylist reads a playlist, following redirects; it returns the body and the final URL.
func fetchHLSPlaylist(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (string, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", liveStreamUserAgent)
	applyRequestHeaders(req.Header, headers)
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return "", nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, liveBacklogPlaylistLimit+1))
	if err != nil {
		return "", nil, err
	}
	// A cut playlist would lack its newest segments and end in half a URI.
	if len(body) > liveBacklogPlaylistLimit {
		return "", nil, fmt.Errorf("playlist larger than %d bytes", liveBacklogPlaylistLimit)
	}
	return string(body), resp.Request.URL, nil
}

// liveBacklogSource is a channel's media playlists as the backlog reads them.
type liveBacklogSource struct {
	videoPlaylist string
	audioPlaylist string // "" when the video segments carry the audio
	video, audio  hlsMediaPlaylist
}

// resolveLiveBacklogSource reads a channel URL (a media playlist, or a master and its chosen
// renditions); ok is false when it is not a usable live HLS source.
func resolveLiveBacklogSource(ctx context.Context, client *http.Client, sourceURL string, headers map[string]string) (liveBacklogSource, bool, error) {
	body, final, err := fetchHLSPlaylist(ctx, client, sourceURL, liveHeadersFor(headers, sourceURL, sourceURL))
	if err != nil {
		return liveBacklogSource{}, false, err
	}
	src := liveBacklogSource{videoPlaylist: final.String(), video: parseHLSMediaPlaylist(body, final)}
	if src.video.ok {
		return src, true, nil
	}
	renditions, isMaster := pickHLSBacklogRenditions(body, final)
	if !isMaster || !isHTTPURL(renditions.VideoURL) || (renditions.AudioURL != "" && !isHTTPURL(renditions.AudioURL)) {
		return liveBacklogSource{}, false, nil
	}
	videoBody, videoURL, err := fetchHLSPlaylist(ctx, client, renditions.VideoURL, liveHeadersFor(headers, sourceURL, renditions.VideoURL))
	if err != nil {
		return liveBacklogSource{}, false, err
	}
	src.videoPlaylist, src.video = videoURL.String(), parseHLSMediaPlaylist(videoBody, videoURL)
	if renditions.AudioURL != "" {
		audioBody, audioURL, err := fetchHLSPlaylist(ctx, client, renditions.AudioURL, liveHeadersFor(headers, sourceURL, renditions.AudioURL))
		if err != nil {
			return liveBacklogSource{}, false, err
		}
		src.audioPlaylist, src.audio = audioURL.String(), parseHLSMediaPlaylist(audioBody, audioURL)
		if !src.audio.ok {
			return liveBacklogSource{}, false, nil
		}
	}
	return src, src.video.ok, nil
}

// liveHeadersFor is headers for a request to target: credentials (Authorization, Cookie and
// Proxy-Authorization) go only to the channel URL's host, not to a CDN or another host a playlist
// points at.
func liveHeadersFor(headers map[string]string, channelURL, target string) map[string]string {
	if len(headers) == 0 {
		return headers
	}
	cu, err1 := url.Parse(channelURL)
	tu, err2 := url.Parse(target)
	if err1 == nil && err2 == nil && cu.Host != "" && strings.EqualFold(cu.Hostname(), tu.Hostname()) {
		return headers
	}
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "authorization", "cookie", "proxy-authorization":
			continue
		}
		out[key] = value
	}
	return out
}

func newLiveBacklogClient() (*http.Client, error) {
	return netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{ResponseHeaderTimeout: 10 * time.Second}, "")
}

// prepareLiveBacklog reads the source at tune-in (inputURL, what FFmpeg reads: the channel URL or
// one variant of it) and, when it has a window to offer, lists the backlog as the session's first
// media sequences. It returns where the live encode's numbering starts (0 without a backlog) and,
// for FFmpeg's HLS demuxer, the live_start_index that makes it start with the source segment after
// the backlog (0: its default).
func (m *HLSManager) prepareLiveBacklog(ctx context.Context, session *HLSSession, channelURL, inputURL string, headers map[string]string) (int, int) {
	window := session.LiveTuning.TimeshiftWindow
	client, err := newLiveBacklogClient()
	if err != nil {
		return 0, 0
	}
	defer client.CloseIdleConnections()
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	src, ok, err := resolveLiveBacklogSource(reqCtx, client, inputURL, headers)
	if !ok {
		if err != nil {
			log.Printf("[hls] live session %s: no timeshift backlog (source playlist: %s)", session.ID, requestsecurity.TextForLog(err.Error()))
		}
		return 0, 0
	}
	targetDuration := 0.0
	for _, seg := range src.video.Segments {
		targetDuration = max(targetDuration, seg.Duration)
	}
	sourceWindow := time.Duration(src.video.duration() * float64(time.Second))
	limit := min(window, sourceWindow-liveBacklogMargin(targetDuration))
	now := time.Now()
	segments := worthwhileLiveBacklog(planLiveBacklog(src.video, src.audio, src.audioPlaylist != "", limit, now, liveBacklogExpiryMargin), now, window)
	if len(segments) == 0 {
		return 0, 0
	}
	newest := segments[len(segments)-1]
	audioKind := ""
	if newest.AudioURL != "" {
		audioKind = liveBacklogSegmentKind(reqCtx, client, newest.AudioURL, liveHeadersFor(headers, channelURL, newest.AudioURL))
	}
	if liveBacklogSegmentKind(reqCtx, client, newest.VideoURL, liveHeadersFor(headers, channelURL, newest.VideoURL)) != liveBacklogSegmentTS ||
		(newest.AudioURL != "" && audioKind != liveBacklogSegmentTS && audioKind != liveBacklogSegmentPacked) {
		log.Printf("[hls] live session %s: no timeshift backlog (the source's segments are neither MPEG-TS nor packed audio)", session.ID)
		return 0, 0
	}
	// The source may have moved on while this ran: FFmpeg starts with the segment after the
	// backlog, counted from the end of the playlist as it is now. FFmpeg reads the playlist itself
	// a moment later; should the source add a segment just then (or a CDN edge serve an older
	// copy), one segment at the seam is missing (or repeated). There is no shared timeline to
	// check against: the live encode's timestamps are its own.
	liveStartIndex, consistent := liveStartIndexAfter(reqCtx, client, src.videoPlaylist, channelURL, headers, newest)
	if !consistent {
		// Segments are looked up by media sequence later: a source whose sequence does not
		// follow its segments (it never advances) would serve other segments under it.
		log.Printf("[hls] live session %s: no timeshift backlog (the source's media sequence does not follow its segments, or the seam lies outside the relay's window)", session.ID)
		return 0, 0
	}

	entries := make([]livePlaylistEntry, len(segments))
	backlogDuration, longest := 0.0, 0.0
	for i, seg := range segments {
		entries[i] = livePlaylistEntry{
			MediaSequence: i,
			URI:           fmt.Sprintf("segment%d.ts", i),
			ExtInf:        fmt.Sprintf("%.6f,", seg.Duration),
			Duration:      seg.Duration,
			Discontinuity: seg.Discontinuity,
		}
		backlogDuration += seg.Duration
		longest = max(longest, seg.Duration)
	}
	session.mu.Lock()
	session.liveBacklog = newLiveBacklog(segments, channelURL, src.videoPlaylist, src.audioPlaylist, headers)
	session.liveBacklog.audioPacked = audioKind == liveBacklogSegmentPacked
	session.livePlaylistWindow = entries
	session.livePlaylistTargetDuration = int(math.Ceil(longest))
	session.liveDiscontinuitySequence = 0
	backlog := session.liveBacklog
	session.mu.Unlock()
	// Decide a separate audio rendition's handling now, from the newest backlog segment, so one that
	// does not line up withdraws the backlog before a player rewinds into it.
	if newest.AudioURL != "" {
		go func() {
			ctx, cancel := context.WithTimeout(backlog.ctx, liveBacklogMuxTimeout)
			defer cancel()
			if _, err := m.liveBacklogAudio(ctx, backlog, newest.VideoURL, newest.AudioURL); errors.Is(err, errLiveBacklogMisaligned) {
				log.Printf("[hls] live session %s: withdrawing the timeshift backlog: %v", session.ID, err)
				session.withdrawLiveBacklog()
			}
		}()
	}
	log.Printf("[hls] live session %s: timeshift backlog of %d segments (%.0fs of the source's %s window, %s), live from index %d",
		session.ID, len(segments), backlogDuration, sourceWindow.Round(time.Second), requestsecurity.URLForLog(channelURL), liveStartIndex)
	return len(segments), liveStartIndex
}

// liveStartIndexAfter reads the source's video playlist as it is now and returns the
// live_start_index (negative, from the end) of the segment after newest, 0 when it is not listed.
// consistent is false when the playlist lists another segment under newest's media sequence, or
// when the segment after newest lies further back than a live input relay lists.
func liveStartIndexAfter(ctx context.Context, client *http.Client, playlistURL, channelURL string, headers map[string]string, newest liveBacklogSegment) (index int, consistent bool) {
	body, base, err := fetchHLSPlaylist(ctx, client, playlistURL, liveHeadersFor(headers, channelURL, playlistURL))
	if err != nil {
		return 0, true
	}
	now := parseHLSMediaPlaylist(body, base)
	for i, seg := range now.Segments {
		if seg.Sequence == newest.Sequence && !sameHLSSegment(seg.URI, newest.VideoURL) {
			return 0, false
		}
		if seg.Sequence == newest.Sequence+1 {
			index = i - len(now.Segments)
		}
	}
	if index < -hlsrelay.LiveWindowSegments {
		// A live input relay lists only its newest segments: FFmpeg would start at the first of
		// them, not after the backlog.
		return 0, false
	}
	return index, true
}

// liveBacklogRestartStartIndex is the live_start_index for a restart whose earlier run wrote no
// live segment (resumeFrom is still the backlog's end): without it FFmpeg would start at the live
// edge, leaving a silent gap after the backlog. 0 when that does not apply or cannot be found.
func (m *HLSManager) liveBacklogRestartStartIndex(ctx context.Context, session *HLSSession, resumeFrom int) int {
	session.mu.RLock()
	backlog := session.liveBacklog
	outputDir := session.OutputDir
	session.mu.RUnlock()
	if backlog == nil || backlog.withdrawn.Load() || len(backlog.segments) == 0 ||
		resumeFrom != len(backlog.segments) || nextLiveSegmentNumber(outputDir) > len(backlog.segments) {
		return 0
	}
	client, err := newLiveBacklogClient()
	if err != nil {
		return 0
	}
	defer client.CloseIdleConnections()
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	backlog.mu.Lock()
	videoPlaylist := backlog.videoPlaylist
	backlog.mu.Unlock()
	index, consistent := liveStartIndexAfter(reqCtx, client, videoPlaylist, backlog.sourceURL, backlog.headers, backlog.segments[len(backlog.segments)-1])
	if !consistent {
		return 0
	}
	return index
}
