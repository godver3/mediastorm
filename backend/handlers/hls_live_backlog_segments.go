package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/internal/requestsecurity"
)

// segmentURLs look a backlog segment up in fresh copies of the source playlists, so expiring
// segment URLs are renewed. When a playlist cannot be read, the playlists are resolved again from
// the channel URL (their own URLs may carry an expired token); when that fails too, the URLs from
// the tune-in are used.
func (b *liveBacklog) segmentURLs(ctx context.Context, seg liveBacklogSegment) (string, string, error) {
	client, err := newLiveBacklogClient()
	if err != nil {
		return seg.VideoURL, seg.AudioURL, nil
	}
	defer client.CloseIdleConnections()
	b.mu.Lock()
	videoPlaylist, audioPlaylist := b.videoPlaylist, b.audioPlaylist
	b.mu.Unlock()

	video, videoOK := b.lookup(ctx, client, videoPlaylist, seg.Sequence)
	audio, audioOK := "", true
	if audioPlaylist != "" {
		audio, audioOK = b.lookup(ctx, client, audioPlaylist, seg.Sequence)
	}
	if !videoOK || !audioOK {
		src, ok, _ := resolveLiveBacklogSource(ctx, client, b.sourceURL, b.headers)
		if !ok || (src.audioPlaylist == "") != (audioPlaylist == "") {
			return seg.VideoURL, seg.AudioURL, nil
		}
		b.mu.Lock()
		b.videoPlaylist, b.audioPlaylist = src.videoPlaylist, src.audioPlaylist
		b.mu.Unlock()
		b.store(src.videoPlaylist, src.video)
		video, videoOK = b.lookup(ctx, client, src.videoPlaylist, seg.Sequence)
		if src.audioPlaylist != "" {
			b.store(src.audioPlaylist, src.audio)
			audio, audioOK = b.lookup(ctx, client, src.audioPlaylist, seg.Sequence)
		}
		if !videoOK || !audioOK {
			return seg.VideoURL, seg.AudioURL, nil
		}
	}
	if video == "" || (audioPlaylist != "" && audio == "") {
		return "", "", errLiveBacklogGone
	}
	// The same file as at tune-in (a token may differ): a source that started its media sequence
	// over (an origin restart) lists other segments under the old numbers.
	if path.Base(urlPath(video)) != path.Base(urlPath(seg.VideoURL)) ||
		(seg.AudioURL != "" && path.Base(urlPath(audio)) != path.Base(urlPath(seg.AudioURL))) {
		return "", "", errLiveBacklogGone
	}
	return video, audio, nil
}

func urlPath(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Path
	}
	return raw
}

// lookup returns a segment's URL from a playlist fetched within liveBacklogPlaylistMaxAge ("" when
// the playlist no longer lists it); ok is false when the playlist cannot be read.
func (b *liveBacklog) lookup(ctx context.Context, client *http.Client, playlistURL string, sequence int) (string, bool) {
	b.mu.Lock()
	cached, ok := b.playlists[playlistURL]
	b.mu.Unlock()
	if !ok || time.Since(cached.fetched) > liveBacklogPlaylistMaxAge {
		body, base, err := fetchHLSPlaylist(ctx, client, playlistURL, liveHeadersFor(b.headers, b.sourceURL, playlistURL))
		if err != nil {
			return "", false
		}
		parsed := parseHLSMediaPlaylist(body, base)
		if !parsed.ok {
			return "", false
		}
		cached = b.store(playlistURL, parsed)
	}
	return cached.uris[sequence], true
}

func (b *liveBacklog) store(playlistURL string, parsed hlsMediaPlaylist) liveBacklogPlaylist {
	cached := liveBacklogPlaylist{fetched: time.Now(), uris: make(map[int]string, len(parsed.Segments))}
	for _, seg := range parsed.Segments {
		cached.uris[seg.Sequence] = seg.URI
	}
	b.mu.Lock()
	// Only the playlists in use are kept: tokenized URLs change with every renewal.
	for url := range b.playlists {
		if url != b.videoPlaylist && url != b.audioPlaylist {
			delete(b.playlists, url)
		}
	}
	b.playlists[playlistURL] = cached
	b.mu.Unlock()
	return cached
}

// ensureLiveBacklogSegment makes backlog segment n unless it exists, waiting until ctx ends. A
// player's request (prefetch false) also marks where it is, so queued work for a position it has
// left is dropped.
func (m *HLSManager) ensureLiveBacklogSegment(ctx context.Context, session *HLSSession, n int, prefetch bool) error {
	session.mu.RLock()
	backlog := session.liveBacklog
	outputDir := session.OutputDir
	stopped := session.Stopped
	windowStart := -1
	if len(session.livePlaylistWindow) > 0 {
		windowStart = session.livePlaylistWindow[0].MediaSequence
	}
	session.mu.RUnlock()
	if backlog == nil || n < 0 || n >= len(backlog.segments) {
		return nil
	}
	// An entry that has left the playlist (or is about to: the source drops it) is not made.
	if n < windowStart || (!backlog.segments[n].Expires.IsZero() && !time.Now().Before(backlog.segments[n].Expires)) {
		return errLiveBacklogGone
	}
	target := filepath.Join(outputDir, fmt.Sprintf("segment%d.ts", n))
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	if stopped || backlog.ctx.Err() != nil {
		return errLiveBacklogStopped
	}
	if !prefetch {
		backlog.noteRequest(n)
	}
	backlog.mu.Lock()
	// A job may have made it since the check above.
	if _, err := os.Stat(target); err == nil {
		backlog.mu.Unlock()
		return nil
	}
	job, running := backlog.inflight[n]
	// A job cancelled for a position the player left is not joined: the player is back.
	if !running || job.ctx.Err() != nil {
		jobCtx, cancel := context.WithTimeout(backlog.ctx, liveBacklogMuxTimeout)
		job = &liveBacklogJob{done: make(chan struct{}), ctx: jobCtx, cancel: cancel, player: !prefetch}
		backlog.inflight[n] = job
		go m.runLiveBacklogJob(session, backlog, n, target, job)
	}
	if !prefetch {
		job.waiters++
	}
	backlog.mu.Unlock()
	if !prefetch {
		defer func() {
			backlog.mu.Lock()
			job.waiters--
			backlog.mu.Unlock()
		}()
	}
	select {
	case <-job.done:
		return job.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// noteLiveBacklogRequest records that a player asked for backlog segment n.
func (s *HLSSession) noteLiveBacklogRequest(n int) {
	s.mu.RLock()
	backlog := s.liveBacklog
	s.mu.RUnlock()
	if backlog != nil {
		backlog.noteRequest(n)
	}
}

// noteRequest moves the player's position to n and stops the work that became stale, queued or
// running, so a seek does not wait behind it; work a player request still waits for goes on.
func (b *liveBacklog) noteRequest(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.latest = n
	for other, job := range b.inflight {
		if b.staleLocked(other) && job.waiters == 0 {
			job.cancel()
		}
	}
}

// abandoned reports whether job n is stale and no player request waits for it.
func (b *liveBacklog) abandoned(n int, job *liveBacklogJob) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.staleLocked(n) && job.waiters == 0
}

// stale reports whether segment n is behind or well ahead of where the player is.
func (b *liveBacklog) stale(n int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.staleLocked(n)
}

func (b *liveBacklog) staleLocked(n int) bool {
	return b.latest >= 0 && (n < b.latest || n > b.latest+liveBacklogPrefetch)
}

func (m *HLSManager) runLiveBacklogJob(session *HLSSession, backlog *liveBacklog, n int, target string, job *liveBacklogJob) {
	defer func() {
		backlog.mu.Lock()
		if backlog.inflight[n] == job {
			delete(backlog.inflight, n)
		}
		backlog.mu.Unlock()
		job.cancel()
		close(job.done)
	}()
	ctx := job.ctx
	stopped := func() error {
		switch {
		case backlog.ctx.Err() != nil:
			return errLiveBacklogStopped
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return fmt.Errorf("backlog segment %d: timed out", n)
		}
		return errLiveBacklogStale
	}
	playerSlot := job.player
	if !playerSlot {
		select {
		case backlog.slots <- struct{}{}:
		case <-ctx.Done():
			job.err = stopped()
			return
		}
	} else {
		select {
		case backlog.playerSlot <- struct{}{}:
		case backlog.slots <- struct{}{}:
			playerSlot = false
		case <-ctx.Done():
			job.err = stopped()
			return
		}
	}
	defer func() {
		if playerSlot {
			<-backlog.playerSlot
		} else {
			<-backlog.slots
		}
	}()
	if backlog.abandoned(n, job) {
		job.err = errLiveBacklogStale
		return
	}

	seg := backlog.segments[n]
	videoURL, audioURL, err := backlog.segmentURLs(ctx, seg)
	if err != nil {
		job.err = fmt.Errorf("backlog segment %d: %w", n, err)
		return
	}
	// A muxed source's audio streams can change between programmes: each segment gets FFmpeg's own
	// pick (most channels, the first of those), encoded, as the live encode does. Only a separate
	// rendition, one stream all along, keeps the decision made once.
	audio, err := liveBacklogAudio{decided: true, stream: liveBacklogAutoAudio}, error(nil)
	if audioURL != "" {
		audio, err = m.liveBacklogAudio(ctx, backlog, videoURL, audioURL)
	}
	if errors.Is(err, errLiveBacklogMisaligned) {
		log.Printf("[hls] live session %s: withdrawing the timeshift backlog: %v", session.ID, err)
		session.withdrawLiveBacklog()
		job.err = errLiveBacklogStopped
		return
	}
	if err != nil {
		// A probe that failed (the source, the network): the next segment tries again.
		job.err = fmt.Errorf("backlog segment %d: %w", n, err)
		return
	}
	// Its own temp file: a cancelled job for the same segment may still be shutting down.
	stamp := time.Now().UnixNano()
	tmp := fmt.Sprintf("%s.%d.tmp", target, stamp)
	audioInput := liveBacklogAudioInput{URL: audioURL}
	if backlog.audioPacked && audioURL != "" {
		// Packed audio: fetched here for its ID3 timestamp, handed to FFmpeg as a file with that
		// timestamp as its offset.
		data, start, err := fetchPackedAudio(ctx, audioURL, liveHeadersFor(backlog.headers, backlog.sourceURL, audioURL))
		if err != nil {
			if ctx.Err() != nil {
				job.err = stopped()
				return
			}
			job.err = fmt.Errorf("backlog segment %d audio: %w", n, err)
			return
		}
		audioFile := fmt.Sprintf("%s.%d.audio", target, stamp)
		if err := os.WriteFile(audioFile, data, 0o644); err != nil {
			job.err = err
			return
		}
		defer os.Remove(audioFile)
		audioInput = liveBacklogAudioInput{URL: audioFile, File: true, Offset: start, Format: packedAudioFormat(data)}
	}
	args := liveBacklogMuxArgsFor(videoURL, audioInput, backlog.headers, backlog.sourceURL, audio, tmp)
	out, err := exec.CommandContext(ctx, m.ffmpegPath, args...).CombinedOutput()
	if err != nil && ctx.Err() == nil {
		// An older segment may carry other audio streams than the newest one the choice was made
		// from (a programme with fewer tracks): FFmpeg's own pick, encoded, as the live encode does.
		_ = os.Remove(tmp)
		args = liveBacklogMuxArgsFor(videoURL, audioInput, backlog.headers, backlog.sourceURL, liveBacklogAudio{decided: true, stream: liveBacklogAutoAudio}, tmp)
		out, err = exec.CommandContext(ctx, m.ffmpegPath, args...).CombinedOutput()
	}
	if err != nil {
		_ = os.Remove(tmp)
		if ctx.Err() != nil {
			job.err = stopped()
			return
		}
		job.err = fmt.Errorf("mux backlog segment %d: %w: %s", n, err, requestsecurity.TextForLog(strings.TrimSpace(string(out))))
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		if _, statErr := os.Stat(target); statErr != nil {
			job.err = err
		}
	}
}

// liveBacklogAudio decides once per session, from the first backlog segment made, which audio
// stream to take (the one FFmpeg picks for the live encode: most channels, the first of those) and
// whether it is stereo AAC to copy. With a separate audio rendition it also checks that the
// rendition's segment starts with the video's; an error means the backlog cannot be used.
func (m *HLSManager) liveBacklogAudio(ctx context.Context, backlog *liveBacklog, videoURL, audioURL string) (liveBacklogAudio, error) {
	current := func() liveBacklogAudio {
		backlog.mu.Lock()
		defer backlog.mu.Unlock()
		return backlog.audio
	}
	if decided := current(); decided.decided {
		return decided, nil
	}
	// One decision at a time: the others wait for it (within their deadline) instead of probing too.
	select {
	case backlog.audioTurn <- struct{}{}:
	case <-ctx.Done():
		return liveBacklogAudio{}, ctx.Err()
	}
	defer func() { <-backlog.audioTurn }()
	if decided := current(); decided.decided {
		return decided, nil
	}
	audioInput, format := videoURL, ""
	var packedStart float64
	if audioURL != "" {
		audioInput = audioURL
		if backlog.audioPacked {
			// Packed audio's timeline is its ID3 timestamp, which ffprobe does not read, and its
			// format is named: ffprobe's guess fails for some segments.
			data, start, err := fetchPackedAudio(ctx, audioURL, liveHeadersFor(backlog.headers, backlog.sourceURL, audioURL))
			if errors.Is(err, errPackedAudioNoTimestamp) {
				return liveBacklogAudio{}, fmt.Errorf("%w (%v)", errLiveBacklogMisaligned, err)
			}
			if err != nil {
				return liveBacklogAudio{}, err
			}
			packedStart, format = start, packedAudioFormat(data)
		}
	}
	streams, err := m.probeLiveBacklogStreams(ctx, liveHeadersFor(backlog.headers, backlog.sourceURL, audioInput), audioInput, format)
	if err != nil {
		return liveBacklogAudio{}, err
	}
	out := liveBacklogAudio{decided: true, stream: -1}
	best, index := -1, 0
	var audioStart float64
	for _, s := range streams {
		if s.codecType != "audio" {
			continue
		}
		if s.channels > best {
			best, out.stream, audioStart = s.channels, index, s.start
			// Only a separate rendition is one stream all along; a muxed source's streams can
			// change between programmes, so its audio is always encoded like the live encode's.
			out.copy = audioURL != "" && s.codec == "aac" && s.channels <= 2
		}
		index++
	}
	if audioURL != "" && best >= 0 {
		if backlog.audioPacked {
			audioStart = packedStart
		}
		videoStreams, err := m.probeLiveBacklogStreams(ctx, liveHeadersFor(backlog.headers, backlog.sourceURL, videoURL), videoURL, "")
		if err != nil {
			return liveBacklogAudio{}, err
		}
		for _, s := range videoStreams {
			if apart := mpegTSTimeApart(s.start, audioStart); s.codecType == "video" && math.Abs(apart) > 1.5 {
				return liveBacklogAudio{}, fmt.Errorf("%w (%.1fs apart)", errLiveBacklogMisaligned, apart)
			}
		}
	}
	backlog.mu.Lock()
	if !backlog.audio.decided {
		backlog.audio = out
	}
	out = backlog.audio
	backlog.mu.Unlock()
	return out, nil
}

// liveBacklogStream is one stream of a probed segment.
type liveBacklogStream struct {
	codecType string
	codec     string
	channels  int
	start     float64
}

// probeLiveBacklogStreams lists a segment's streams; format names its demuxer ("" to guess).
func (m *HLSManager) probeLiveBacklogStreams(ctx context.Context, headers map[string]string, input, format string) ([]liveBacklogStream, error) {
	args := []string{"-v", "error", "-protocol_whitelist", liveBacklogProtocols, "-rw_timeout", liveBacklogReadTimeout, "-user_agent", liveStreamUserAgent}
	if h := ffmpegHeadersArg(headers); h != "" {
		args = append(args, "-headers", h)
	}
	if format != "" {
		args = append(args, "-f", format)
	}
	args = append(args, "-show_entries", "stream=codec_type,codec_name,channels,start_time", "-of", "csv=p=0", input)
	out, err := exec.CommandContext(ctx, m.ffprobePath, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("probe backlog segment: %w", err)
	}
	return parseLiveBacklogStreams(string(out)), nil
}

// parseLiveBacklogStreams reads ffprobe's csv lines: codec_name,codec_type,channels,start_time for
// audio, codec_name,codec_type,start_time for video (fields in ffprobe's order).
func parseLiveBacklogStreams(out string) []liveBacklogStream {
	var streams []liveBacklogStream
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) < 2 {
			continue
		}
		s := liveBacklogStream{codec: fields[0], codecType: fields[1]}
		rest := fields[2:]
		if s.codecType == "audio" && len(rest) > 0 {
			s.channels, _ = strconv.Atoi(rest[0])
			rest = rest[1:]
		}
		if len(rest) > 0 {
			s.start, _ = strconv.ParseFloat(rest[len(rest)-1], 64)
		}
		streams = append(streams, s)
	}
	return streams
}
