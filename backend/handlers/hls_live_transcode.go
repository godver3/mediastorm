package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/internal/netproxy"
	"novastream/internal/requestsecurity"
)

// startLiveTranscoding starts FFmpeg for live TV HLS output. `resumeFrom` is 0 for a fresh session
// and the next segment number when restarting a starved one, which appends to the existing playlist
// instead of truncating it.
func (m *HLSManager) startLiveTranscoding(ctx context.Context, session *HLSSession, resumeFrom int) error {
	if resumeFrom > 0 {
		log.Printf("[hls] live session %s: restarting live transcoding for %s at segment %d",
			session.ID, session.Path, resumeFrom)
	} else {
		log.Printf("[hls] live session %s: starting live transcoding for %s", session.ID, session.Path)
	}
	if err := os.MkdirAll(session.OutputDir, 0755); err != nil {
		return fmt.Errorf("create output dir %s: %w", session.OutputDir, err)
	}

	playlistPath := filepath.Join(session.OutputDir, "stream.m3u8")
	segmentPattern := filepath.Join(session.OutputDir, "segment%d.ts")
	// When a proxy is configured we cannot let ffmpeg reach the provider
	// directly: providers reject non-proxy source IPs (401) and redirect .ts
	// requests to CDN nodes that require a User-Agent. ffmpeg also cannot use a
	// SOCKS5 proxy natively. Fetch through the proxied Go client (which sets the
	// User-Agent and follows redirects) and pipe it into ffmpeg's stdin instead.
	var proxyBody io.ReadCloser
	inputArg := session.Path
	inputHeaders := session.LiveTuning.RequestHeaders
	sharedInput := false
	// The source answered with a playlist rather than a transport stream.
	hlsUpstream := false
	// Share the provider connection with any other session on this channel; see
	// live_upstream_share.go. HLS inputs are left to FFmpeg below.
	if key := liveUpstreamShareKey(session.Path, session.LiveTuning); key != "" {
		if aliased := sharedLiveUpstreams.AliasKey(session.LiveTuning.ShareAlias); aliased != "" && aliased != key && sharedLiveUpstreams.Subscribers(aliased) > 0 {
			// Same channel, resolved to another URL this tune: ride the open connection.
			key = aliased
			session.mu.Lock()
			session.LiveUpstreamKey = key
			session.mu.Unlock()
		}
		sub, shared, err := sharedLiveUpstreams.Subscribe(key, requestsecurity.URLForLog(session.Path), openLiveUpstream(session))
		switch {
		case err == nil:
			// Idempotent; also covers any return before the stdin copier owns it.
			defer sub.Close()
			proxyBody = sub
			inputArg = "pipe:0"
			sharedInput = true
			if shared {
				log.Printf("[hls] live session %s: joined shared upstream connection (%d viewer(s))",
					session.ID, sharedLiveUpstreams.Subscribers(key))
			} else {
				log.Printf("[hls] live session %s: opened shared upstream connection", session.ID)
			}
		case errors.Is(err, errLiveUpstreamNotTS):
			hlsUpstream = true
			log.Printf("[hls] live session %s: upstream is an HLS playlist, letting FFmpeg read it directly", session.ID)
		case session.LiveTuning.HDHomeRunInput:
			return fmt.Errorf("open HDHomeRun stream: %w", err)
		default:
			return fmt.Errorf("open live stream: %w", err)
		}
	}
	if session.LiveTuning.HDHomeRunInput && proxyBody == nil {
		var err error
		proxyBody, err = openHDHomeRunStream(ctx, session.Path, session.LiveTuning.ProxyURL)
		if err != nil {
			return fmt.Errorf("open HDHomeRun stream: %w", err)
		}
		defer proxyBody.Close()
		inputArg = "pipe:0"
	}
	encodeVideo := false
	// Native targets copy video; web ones only browser-safe H.264 (hls_live_web_copy.go).
	// Only the web player asks for the copy (it falls back to the encode itself); other web
	// callers such as the Jellyfin bridge keep the libx264 encode.
	webCopyTarget := isWebBrowserPlaybackTarget(session.PlaybackTarget) && session.LiveTuning.WebVideoCopy
	nativeTarget := isNativeLivePlaybackTarget(session.PlaybackTarget)
	copyVideo := nativeTarget
	// Video transcoding disabled server-wide: every target keeps the channel's video. Browsers,
	// Cast and the Jellyfin bridge get it as a web copy (AAC audio) without the codec check, and a
	// tuner's MPEG-2 is not encoded.
	noVideoEncode := m.videoTranscodingDisabled() && !session.LiveTuning.AllowVideoEncode
	if noVideoEncode && !nativeTarget {
		webCopyTarget = true
	}
	webDecided := false
	// Whether this run's check found an answer (a codec), not just an error or a timeout.
	webCheckAnswered := false
	if webCopyTarget {
		// A restart keeps the first run's decision: a provider that just dropped must not turn a
		// copying session into an encoding one, and a rebuild should not wait for another check.
		session.mu.RLock()
		if session.webVideoCopyDecided {
			copyVideo, webDecided = session.webVideoCopy, true
		}
		session.mu.RUnlock()
	}
	if proxyBody != nil && !noVideoEncode && ((session.LiveTuning.EncodeMPEG2Video && nativeTarget) || (webCopyTarget && !webDecided)) {
		var codec string
		codec, proxyBody = peekLiveTSVideoCodec(proxyBody, liveCodecPeekLimit, liveCodecPeekTimeout)
		if webCopyTarget {
			copyVideo, webDecided, webCheckAnswered = codec == "h264", true, codec != ""
			log.Printf("[hls] live session %s: web video=%q copy=%v", session.ID, codec, copyVideo)
		} else {
			encodeVideo = codec == "mpeg2"
			log.Printf("[hls] live session %s: tuner video=%q encode=%v", session.ID, codec, encodeVideo)
		}
	}
	if session.LiveProvider == "stremio" && (session.LiveTuning.ForceHLSInput || inputLooksLikeHLS(session.Path)) {
		relay, err := startLiveHLSInputRelay(ctx, session.Path, session.LiveTuning.ProxyURL, inputHeaders)
		if err != nil {
			return fmt.Errorf("create live HLS input relay: %w", err)
		}
		defer relay.Close()
		inputArg = relay.URL
		inputHeaders = nil
		log.Printf("[hls] live session %s: using segment-normalizing HLS input relay", session.ID)
	}
	hlsInput := hlsUpstream || session.LiveTuning.ForceHLSInput || inputLooksLikeHLS(session.Path)
	// FFmpeg reads a (possibly) master playlist: stalls get the short budget (liveStallTimeout).
	masterInput := false
	// FFmpeg reads a variant picked from the channel's master (or a trimmed master).
	picked := false
	// One muxed variant instead of FFmpeg's pick across a master's renditions (hls_live_variant.go).
	if hlsInput && inputArg == session.Path && proxyBody == nil && !session.LiveTuning.HDHomeRunInput &&
		strings.TrimSpace(session.LiveTuning.ProxyURL) == "" {
		pick, reason := resolveLiveHLSVariant(ctx, session.Path, inputHeaders)
		if pick.Master != "" {
			// Variants with separate audio: one variant and its audio rendition, served as a
			// trimmed master. Still two playlists, so a stall keeps the short budget.
			masterURL, stopMaster, err := serveLiveHLSMaster(ctx, pick.Master)
			if err != nil {
				log.Printf("[hls] live session %s: reading the channel URL as is (trimmed master: %v)", session.ID, err)
				masterInput = true
			} else {
				defer stopMaster()
				inputArg, picked = masterURL, true
				masterInput = true
				log.Printf("[hls] live session %s: reading one variant and its audio rendition of the master playlist", session.ID)
			}
		} else if pick.Variant != "" {
			inputArg, picked = pick.Variant, true
			log.Printf("[hls] live session %s: reading one muxed variant of the master playlist: %s",
				session.ID, requestsecurity.URLForLog(pick.Variant))
		} else {
			log.Printf("[hls] live session %s: reading the channel URL as is (no single variant: %s)", session.ID, reason)
			masterInput = liveHLSMaybeMaster(reason)
		}
	}
	// The timeshift backlog reads the source itself, not the relay below (which ends with this run).
	backlogInput := inputArg
	if picked {
		// FFmpeg reads the picked variant through a relay that gives every segment one stream
		// layout (hlsrelay.StartNormalized): stitched ads move the streams to other PIDs.
		relay, err := startLiveHLSLayoutRelay(ctx, inputArg, inputHeaders)
		if err != nil {
			log.Printf("[hls] live session %s: reading the variant without the layout relay: %v", session.ID, err)
		} else {
			defer relay.Close()
			inputArg = relay.URL
		}
	}
	if proxyURL := strings.TrimSpace(session.LiveTuning.ProxyURL); proxyURL != "" && inputArg == session.Path && proxyBody == nil {
		client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{ResponseHeaderTimeout: 15 * time.Second}, proxyURL)
		if err != nil {
			return fmt.Errorf("create proxied live client: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, session.Path, nil)
		if err != nil {
			return fmt.Errorf("prepare proxied live request: %w", err)
		}
		req.Header.Set("User-Agent", liveStreamUserAgent)
		applyRequestHeaders(req.Header, session.LiveTuning.RequestHeaders)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("open proxied live stream: %w", err)
		}
		if resp.StatusCode >= http.StatusBadRequest {
			resp.Body.Close()
			return fmt.Errorf("proxied live stream returned status %d", resp.StatusCode)
		}
		proxyBody = resp.Body
		inputArg = "pipe:0"
		log.Printf("[hls] live session %s: streaming upstream via proxy %s", session.ID, requestsecurity.URLForLog(proxyURL))
	}

	// A web session reading its input by URL checks the source's video before FFmpeg starts; one
	// fed through a pipe that was not peeked above (a proxy) keeps the encode.
	if webCopyTarget && !webDecided && proxyBody == nil && !noVideoEncode {
		// The channel URL is read directly only where FFmpeg would read it directly too.
		masterURL := session.Path
		if strings.TrimSpace(session.LiveTuning.ProxyURL) != "" {
			masterURL = ""
		}
		copyVideo, webCheckAnswered = m.liveWebVideoCopy(ctx, session.ID, masterURL, session.LiveTuning.RequestHeaders, inputArg, inputHeaders, hlsInput)
	}
	if webCopyTarget {
		session.mu.Lock()
		if session.webVideoCopyDecided {
			// Kept from an earlier run, or a switch to the encode that came meanwhile.
			copyVideo = session.webVideoCopy
		} else if webCheckAnswered {
			session.webVideoCopy, session.webVideoCopyDecided = copyVideo, true
		}
		// A probe that failed decided "encode" too (liveWebVideoCopy), so a restart does not probe
		// again; only a peek that found no codec leaves the decision to the next run.
		session.mu.Unlock()
	}
	if noVideoEncode {
		copyVideo, encodeVideo = true, false
	}

	// Build FFmpeg args optimized for live input
	args := []string{}
	if proxyBody == nil {
		// -nostdin only matters when not feeding the input over stdin.
		args = append(args, "-nostdin")
	}
	protocols := "file,http,https,pipe,tcp,tls,crypto,udp,rtp,rtmp"
	if session.LiveTuning.HDHomeRunInput {
		protocols = "pipe"
	}
	args = append(args,
		"-y",
		"-loglevel", "warning",
		"-protocol_whitelist", protocols,
	)

	// Apply probe/analyze settings (these mirror StreamChannel in live.go)
	if session.LiveTuning.ProbeSizeMB > 0 {
		args = append(args, "-probesize", fmt.Sprintf("%d", session.LiveTuning.ProbeSizeMB*1024*1024))
	}
	if session.LiveTuning.AnalyzeDurationSec > 0 {
		args = append(args, "-analyzeduration", fmt.Sprintf("%d", session.LiveTuning.AnalyzeDurationSec*1000000))
	}

	// Low latency mode: reduce buffering
	if session.LiveTuning.LowLatency {
		args = append(args, "-fflags", "+genpts+nobuffer+discardcorrupt", "-flags", "+low_delay")
	} else {
		args = append(args, "-fflags", "+genpts+discardcorrupt")
	}

	// HTTP-specific input options (User-Agent, reconnection) only apply when
	// ffmpeg reads the provider URL directly. On the proxied path the input is
	// pipe:0 and these options are rejected ("Option reconnect not found").
	if proxyBody == nil {
		if !hasRequestHeader(inputHeaders, "User-Agent") {
			args = append(args, "-user_agent", liveStreamUserAgent)
		}
		args = append(args,
			"-rw_timeout", "30000000",
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "5",
		)
		if headerArg := ffmpegHeadersArg(inputHeaders); headerArg != "" {
			args = append(args, "-headers", headerArg)
		}
		// These are HLS-demuxer-private options. Some Stremio/live providers proxy
		// HLS segments through signed URLs without .ts/.m4s extensions, which the
		// HLS demuxer rejects by default. Only apply them for actual .m3u8 inputs —
		// for a direct MPEG-TS (.ts) input the mpegts demuxer is selected and these
		// options abort the command ("Option ... not found").
		if hlsInput {
			args = append(args,
				"-allowed_extensions", "ALL",
				"-allowed_segment_extensions", "ALL",
				"-extension_picky", "0",
			)
		}
	}

	if session.LiveTuning.HDHomeRunInput || sharedInput {
		args = append(args, "-f", "mpegts")
	}
	startNumber := resumeFrom
	if resumeFrom == 0 && session.isTimeshiftSession() && !session.LiveTuning.NoTimeshiftBacklog && copyVideo && !encodeVideo &&
		hlsInput && proxyBody == nil && !session.LiveTuning.HDHomeRunInput && session.LiveProvider != "stremio" &&
		strings.TrimSpace(session.LiveTuning.ProxyURL) == "" {
		// The part of the source's own DVR window the timeshift window covers (hls_live_backlog.go);
		// the live encode then starts with the source segment after it.
		var liveStartIndex int
		startNumber, liveStartIndex = m.prepareLiveBacklog(ctx, session, session.Path, backlogInput, inputHeaders)
		if liveStartIndex < 0 {
			args = append(args, "-live_start_index", strconv.Itoa(liveStartIndex))
		}
	} else if resumeFrom > 0 && hlsInput && proxyBody == nil {
		// A first run that died before writing a live segment: start after the backlog again.
		if liveStartIndex := m.liveBacklogRestartStartIndex(ctx, session, resumeFrom); liveStartIndex < 0 {
			args = append(args, "-live_start_index", strconv.Itoa(liveStartIndex))
		}
	}
	args = append(args, "-i", inputArg)
	// Audio transcoding disabled server-wide: the channel's audio is copied, except with a
	// timeshift window, which keeps its uniform stereo AAC (a channel's audio changes between
	// programmes; one rewindable playlist must not change codec).
	keepAudio := m.audioTranscodingDisabled() && !session.LiveTuning.AllowAudioEncode && session.LiveTuning.TimeshiftWindow <= 0
	session.mu.Lock()
	if copyVideo && encodeVideo {
		session.VideoEncoder = "libx264"
		session.outputPlan = &HLSOutputPlan{Live: true, Encoder: "libx264", VideoCodec: "h264", AudioCodec: "aac"}
		log.Printf("[hls] live session %s: MPEG-2 tuner video for an HLS client (video=libx264 audio=aac)", session.ID)
	} else if copyVideo {
		session.VideoEncoder = "copy"
		recordLiveOutputPlan(session, true)
		audioMode := "copy"
		if session.LiveTuning.TimeshiftWindow > 0 || webCopyTarget {
			audioMode = "aac"
			session.outputPlan.AudioCopied = false
			session.outputPlan.AudioCodec = "aac"
		}
		log.Printf("[hls] live session %s: using native transmux mode (video=copy audio=%s target=%q)", session.ID, audioMode, session.PlaybackTarget)
	} else {
		session.VideoEncoder = "libx264"
		recordLiveOutputPlan(session, false)
		log.Printf("[hls] live session %s: using compatibility transcode mode (video=libx264 audio=aac target=%q)", session.ID, session.PlaybackTarget)
	}
	if keepAudio && session.outputPlan != nil {
		session.outputPlan.AudioCopied, session.outputPlan.AudioCodec = true, ""
	}
	session.mu.Unlock()
	outputArgs := liveHLSOutputArgsFor(copyVideo, segmentPattern, playlistPath, startNumber)
	if encodeVideo {
		outputArgs = liveVideoEncodeArgs(outputArgs)
	} else if copyVideo && webCopyTarget && !keepAudio {
		// Browsers cannot play AC-3/MP2 or reliably multichannel AAC.
		outputArgs = liveStereoAACAudio(outputArgs)
	}
	if keepAudio {
		outputArgs = liveCopyAudio(outputArgs)
	}
	outputArgs = applyTimeshiftAudio(applyTimeshiftListSize(outputArgs, session.LiveTuning.TimeshiftWindow), session.LiveTuning.TimeshiftWindow)
	args = append(args, outputArgs...)

	log.Printf("[hls] live session %s: starting FFmpeg with args: %v", session.ID, args)

	cmd := exec.CommandContext(ctx, m.ffmpegPath, args...)
	cmd.Dir = session.OutputDir
	if proxyBody != nil {
		// Own the copier so Cmd.Wait does not join a Read blocked on a silent
		// source after the encoder exits or is killed by the watchdog. Close the
		// body before joining, releasing the connection (or this session's share
		// of it) before the supervisor restarts.
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("create live input pipe: %w", err)
		}
		inputDone := make(chan struct{})
		go func() {
			defer close(inputDone)
			_, _ = io.Copy(stdin, proxyBody)
			_ = stdin.Close()
		}()
		defer func() {
			_ = proxyBody.Close()
			_ = stdin.Close()
			<-inputDone
		}()
	}

	// Capture stderr for logging
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("create stderr pipe: %w", err)
	}

	session.mu.Lock()
	session.FFmpegCmd = cmd
	startErr := cmd.Start()
	pid := 0
	if startErr == nil {
		pid = cmd.Process.Pid
		session.FFmpegPID = pid
	}
	// A switch to the encode (ForceLiveVideoEncode) that came after this run read its decision
	// found no process to stop: stop this one. An encoding run after a switch is where the
	// playlist starts again (the copied segments before it leave).
	switchedMeanwhile := startErr == nil && webCopyTarget && copyVideo && !noVideoEncode && session.webVideoCopyDecided && !session.webVideoCopy
	session.liveRunCopiedWeb = startErr == nil && webCopyTarget && copyVideo
	if startErr == nil && webCopyTarget && !copyVideo && session.webEncodePending {
		session.liveEncodedFrom, session.webEncodePending = startNumber, false
	}
	session.mu.Unlock()

	if startErr != nil {
		return fmt.Errorf("start ffmpeg: %w", startErr)
	}
	if switchedMeanwhile {
		log.Printf("[hls] live session %s: switched to the encode while starting; rebuilding", session.ID)
		session.withdrawLiveBacklog()
		_ = cmd.Process.Kill()
	}

	log.Printf("[hls] live session %s: FFmpeg started (PID=%d)", session.ID, pid)

	session.mu.Lock()
	if session.liveDamage == nil {
		session.liveDamage = newLiveUpstreamDamage()
	}
	damage := session.liveDamage
	session.mu.Unlock()

	// Log stderr in background
	go func() {
		buf := make([]byte, 4096)
		var layout liveLayoutWatch
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				log.Printf("[hls] live session %s: FFmpeg: %s", session.ID, text)
				damage.observe(session.ID, text, time.Now())
				// See hls_live_layout.go: a late audio/video stream is one FFmpeg will never map.
				// Only stitched HLS sources splice in differently muxed segments; a plain MPEG-TS
				// channel that adds a track late is left alone rather than cycled.
				layoutChanged := hlsInput && layout.observe(text)
				if hlsInput && layout.takeDataStream() {
					// Restarts only if the output then stalls (liveLayoutStallRestartDue).
					session.liveLayout.noteDataStream(time.Now())
				}
				if layoutChanged {
					if session.liveLayout.claim(time.Now()) {
						log.Printf("[hls] live session %s: input stream layout changed; restarting FFmpeg to map the new streams", session.ID)
						if cmd.Process != nil {
							_ = cmd.Process.Kill()
						}
					} else {
						log.Printf("[hls] live session %s: input stream layout changed again; restart cap (%d in %v) reached, continuing",
							session.ID, liveLayoutRestartLimit, liveRestartWindow)
					}
				}
			}
			if err != nil {
				break
			}
		}
	}()

	// Closed when this FFmpeg run ends, so every watcher below dies with the process it was started
	// for. Without it a restart leaves the previous run's goroutines polling: they hold a dead `cmd`,
	// and the idle one would still set IdleTimeoutTriggered — a flag the supervisor reads to decide
	// the session was stopped deliberately, which would strand a channel the viewer is watching.
	processDone := make(chan struct{})

	// Start idle timeout goroutine - kills FFmpeg if no segments requested for hlsIdleTimeout
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-processDone:
				return
			case <-ticker.C:
				// A paused timeshift player fetches nothing, so its window is pruned here too.
				m.pruneTimeshiftSegments(session)
				session.mu.RLock()
				lastRequest := session.LastSegmentRequest
				segmentCount := session.SegmentRequestCount
				idleLimit := liveIdleTimeout(session)
				session.mu.RUnlock()

				idleTime := time.Since(lastRequest)

				// Startup timeout: if no segment requests after 30s, kill FFmpeg
				// (Live sessions don't use prequeue, so always apply startup timeout)
				if segmentCount == 0 && idleTime > hlsStartupTimeout {
					log.Printf("[hls] live session %s: STARTUP_TIMEOUT - no segment requests after %v",
						session.ID, idleTime)
					session.mu.Lock()
					session.IdleTimeoutTriggered = true
					session.mu.Unlock()
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
					return
				}

				// Idle timeout: if no segment requests for hlsIdleTimeout after playback started
				if segmentCount > 0 && idleTime > idleLimit {
					log.Printf("[hls] live session %s: IDLE_TIMEOUT - no requests for %v (%d segments served)",
						session.ID, idleTime, segmentCount)
					session.mu.Lock()
					session.IdleTimeoutTriggered = true
					session.mu.Unlock()
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
					return
				}
			}
		}
	}()

	// Starvation watchdog. A provider that closes its connection leaves FFmpeg alive and reconnecting
	// while its output falls behind realtime: segments arrive every 7-16s instead of every 2, and a
	// player at the live edge drains its buffer and freezes. FFmpeg never exits, so nothing else here
	// notices. Killing it hands the session to the supervisor, which rebuilds it in place.
	//
	// Only while somebody is actually watching: a session nobody has requested a segment from yet is
	// the startup timeout's business, and one nobody is reading any more is the idle timeout's.
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		lastSeen := nextLiveSegmentNumber(session.OutputDir)
		lastProgress := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-idleDone:
				return
			case <-processDone:
				return
			case <-ticker.C:
				session.mu.RLock()
				consumed := session.SegmentRequestCount > 0
				session.mu.RUnlock()
				if !consumed {
					lastProgress = time.Now()
					continue
				}
				if current := nextLiveSegmentNumber(session.OutputDir); current != lastSeen {
					lastSeen = current
					lastProgress = time.Now()
					continue
				}
				// A late data stream followed by silence is an ad break FFmpeg cannot follow
				// (hls_live_layout.go): restart now, as a layout change, not after the full budget.
				if hlsInput && liveLayoutStallRestartDue(session.liveLayout.lastDataStream(), lastProgress, time.Now()) {
					if session.liveLayout.claim(time.Now()) {
						log.Printf("[hls] live session %s: no new segment for %v after a new input data stream; restarting FFmpeg to map the new streams",
							session.ID, time.Since(lastProgress).Round(time.Second))
						if cmd.Process != nil {
							_ = cmd.Process.Kill()
						}
						return
					}
				}
				stallTimeout := liveStallTimeout(session.OutputDir, masterInput)
				if time.Since(lastProgress) < stallTimeout {
					continue
				}
				// A master-playlist stall is the ad-break freeze, not a failing provider: restart as a
				// layout change so a multi-ad break does not spend the failure budget.
				if masterInput && session.liveLayout.claim(time.Now()) {
					log.Printf("[hls] live session %s: STARVED reading the master playlist - no new segment for %v (budget=%v), restarting FFmpeg",
						session.ID, time.Since(lastProgress).Round(time.Second), stallTimeout)
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
					return
				}
				log.Printf("[hls] live session %s: STARVED - no new segment for %v (budget=%v), restarting FFmpeg",
					session.ID, time.Since(lastProgress), stallTimeout)
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				return
			}
		}
	}()

	// Wait for FFmpeg to complete
	err = cmd.Wait()
	// Retires this run's watchers before anything returns, including the error paths below: a
	// restart starts its own, and two generations polling one session is how a stale one ends up
	// killing a healthy process or flagging a deliberate stop that never happened.
	close(processDone)
	if err != nil {
		if ctx.Err() != nil {
			log.Printf("[hls] live session %s: FFmpeg stopped (context cancelled)", session.ID)
			return nil
		}
		return fmt.Errorf("ffmpeg exited with error: %w", err)
	}

	log.Printf("[hls] live session %s: FFmpeg completed normally", session.ID)
	return nil
}
