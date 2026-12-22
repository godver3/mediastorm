package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"novastream/internal/requestsecurity"
)

// startLiveTranscoding starts FFmpeg for live TV HLS output. `resumeFrom` is 0 for a fresh session
// and the next segment number when restarting a starved one, which appends to the existing playlist
// instead of truncating it.
func (m *HLSManager) startLiveTranscoding(ctx context.Context, session *HLSSession, resumeFrom int) error {
	run := &liveTranscodeRun{m: m, ctx: ctx, session: session, resumeFrom: resumeFrom}

	if run.resumeFrom > 0 {
		log.Printf("[hls] live session %s: restarting live transcoding for %s at segment %d",
			run.session.ID, run.session.Path, run.resumeFrom)
	} else {
		log.Printf("[hls] live session %s: starting live transcoding for %s", run.session.ID, run.session.Path)
	}

	// CleanupSession marks the session stopped (under this lock) before it removes the directory:
	// a run that comes to it later must not bring the directory back, which nothing would remove.
	run.session.mu.Lock()
	stopped := run.session.Stopped
	var mkdirErr error
	if !stopped {
		mkdirErr = os.MkdirAll(run.session.OutputDir, 0755)
	}
	run.session.mu.Unlock()
	if stopped {
		log.Printf("[hls] live session %s: transcoding start skipped because the session was stopped", run.session.ID)
		return nil
	}
	if mkdirErr != nil {
		return fmt.Errorf("create output dir %s: %w", run.session.OutputDir, mkdirErr)
	}

	run.playlistPath = filepath.Join(run.session.OutputDir, "stream.m3u8")

	run.segmentPattern = filepath.Join(run.session.OutputDir, "segment%d.ts")

	// When a proxy is configured we cannot let ffmpeg reach the provider
	// directly: providers reject non-proxy source IPs (401) and redirect .ts
	// requests to CDN nodes that require a User-Agent. ffmpeg also cannot use a
	// SOCKS5 proxy natively. Fetch through the proxied Go client (which sets the
	// User-Agent and follows redirects) and pipe it into ffmpeg's stdin instead.

	run.inputArg = run.session.Path

	run.inputHeaders = run.session.LiveTuning.RequestHeaders

	run.sharedInput = false

	// The source answered with a playlist rather than a transport stream.
	hlsUpstream := false

	// Share the provider connection with any other session on this channel; see
	// live_upstream_share.go. HLS inputs are left to FFmpeg below.
	if key := liveUpstreamShareKey(run.session.Path, run.session.LiveTuning); key != "" {
		if aliased := sharedLiveUpstreams.AliasKey(run.session.LiveTuning.ShareAlias); aliased != "" && aliased != key && sharedLiveUpstreams.Subscribers(aliased) > 0 {
			// Same channel, resolved to another URL this tune: ride the open connection.
			key = aliased
			run.session.mu.Lock()
			run.session.LiveUpstreamKey = key
			run.session.mu.Unlock()
		}
		sub, shared, err := sharedLiveUpstreams.Subscribe(key, requestsecurity.URLForLog(run.session.Path), openLiveUpstream(run.session))
		switch {
		case err == nil:
			// Idempotent; also covers any return before the stdin copier owns it.
			defer sub.Close()
			run.proxyBody = sub
			run.inputArg = "pipe:0"
			run.sharedInput = true
			if shared {
				log.Printf("[hls] live session %s: joined shared upstream connection (%d viewer(s))",
					run.session.ID, sharedLiveUpstreams.Subscribers(key))
			} else {
				log.Printf("[hls] live session %s: opened shared upstream connection", run.session.ID)
			}
		case errors.Is(err, errLiveUpstreamNotTS):
			hlsUpstream = true
			log.Printf("[hls] live session %s: upstream is an HLS playlist, letting FFmpeg read it directly", run.session.ID)
		case run.session.LiveTuning.HDHomeRunInput:
			return fmt.Errorf("open HDHomeRun stream: %w", err)
		default:
			return fmt.Errorf("open live stream: %w", err)
		}
	}

	if run.session.LiveTuning.HDHomeRunInput && run.proxyBody == nil {
		var err error
		run.proxyBody, err = openHDHomeRunStream(run.ctx, run.session.Path, run.session.LiveTuning.ProxyURL)
		if err != nil {
			return fmt.Errorf("open HDHomeRun stream: %w", err)
		}
		defer run.proxyBody.Close()
		run.inputArg = "pipe:0"
	}

	run.encodeVideo = false

	// Native targets copy video; web ones only browser-safe H.264 (hls_live_web_copy.go).
	// Only the web player asks for the copy (it falls back to the encode itself); other web
	// callers such as the Jellyfin bridge keep the libx264 encode.
	run.webCopyTarget = isWebBrowserPlaybackTarget(run.session.PlaybackTarget) && run.session.LiveTuning.WebVideoCopy

	nativeTarget := isNativeLivePlaybackTarget(run.session.PlaybackTarget)

	run.copyVideo = nativeTarget

	// Video transcoding disabled server-wide: every target keeps the channel's video. Browsers,
	// Cast and the Jellyfin bridge get it as a web copy (AAC audio) without the codec check, and a
	// tuner's MPEG-2 is not encoded.
	run.noVideoEncode = run.m.videoTranscodingDisabled() && !run.session.LiveTuning.AllowVideoEncode

	if run.noVideoEncode && !nativeTarget {
		run.webCopyTarget = true
	}

	run.webDecided = false

	// Whether this run's check found an answer (a codec), not just an error or a timeout.
	run.webCheckAnswered = false

	if run.webCopyTarget {
		// A restart keeps the first run's decision: a provider that just dropped must not turn a
		// copying session into an encoding one, and a rebuild should not wait for another check.
		run.session.mu.RLock()
		if run.session.webVideoCopyDecided {
			run.copyVideo, run.webDecided = run.session.webVideoCopy, true
		}
		run.session.mu.RUnlock()
	}

	if run.proxyBody != nil && !run.noVideoEncode && ((run.session.LiveTuning.EncodeMPEG2Video && nativeTarget) || (run.webCopyTarget && !run.webDecided)) {
		var codec string
		codec, run.proxyBody = peekLiveTSVideoCodec(run.proxyBody, liveCodecPeekLimit, liveCodecPeekTimeout)
		if run.webCopyTarget {
			run.copyVideo, run.webDecided, run.webCheckAnswered = codec == "h264", true, codec != ""
			log.Printf("[hls] live session %s: web video=%q copy=%v", run.session.ID, codec, run.copyVideo)
		} else {
			run.encodeVideo = codec == "mpeg2"
			log.Printf("[hls] live session %s: tuner video=%q encode=%v", run.session.ID, codec, run.encodeVideo)
		}
	}

	if run.session.LiveProvider == "stremio" && (run.session.LiveTuning.ForceHLSInput || inputLooksLikeHLS(run.session.Path)) {
		relay, err := startLiveHLSInputRelay(run.ctx, run.session.Path, run.session.LiveTuning.ProxyURL, run.inputHeaders)
		if err != nil {
			return fmt.Errorf("create live HLS input relay: %w", err)
		}
		defer relay.Close()
		run.inputArg = relay.URL
		run.inputHeaders = nil
		log.Printf("[hls] live session %s: using segment-normalizing HLS input relay", run.session.ID)
	}

	run.hlsInput = hlsUpstream || run.session.LiveTuning.ForceHLSInput || inputLooksLikeHLS(run.session.Path)

	// FFmpeg reads a (possibly) master playlist: stalls get the short budget (liveStallTimeout).
	run.masterInput = false

	// FFmpeg reads a variant picked from the channel's master (or a trimmed master).
	picked := false

	// One muxed variant instead of FFmpeg's pick across a master's renditions (hls_live_variant.go).
	if run.hlsInput && run.inputArg == run.session.Path && run.proxyBody == nil && !run.session.LiveTuning.HDHomeRunInput &&
		strings.TrimSpace(run.session.LiveTuning.ProxyURL) == "" {
		pick, reason := resolveLiveHLSVariant(run.ctx, run.session.Path, run.inputHeaders)
		if pick.Master != "" {
			// Variants with separate audio: one variant and its audio rendition, served as a
			// trimmed master. Still two playlists, so a stall keeps the short budget.
			masterURL, stopMaster, err := serveLiveHLSMaster(run.ctx, pick.Master)
			if err != nil {
				log.Printf("[hls] live session %s: reading the channel URL as is (trimmed master: %v)", run.session.ID, err)
				run.masterInput = true
			} else {
				defer stopMaster()
				run.inputArg, picked = masterURL, true
				run.masterInput = true
				log.Printf("[hls] live session %s: reading one variant and its audio rendition of the master playlist", run.session.ID)
			}
		} else if pick.Variant != "" {
			run.inputArg, picked = pick.Variant, true
			log.Printf("[hls] live session %s: reading one muxed variant of the master playlist: %s",
				run.session.ID, requestsecurity.URLForLog(pick.Variant))
		} else {
			log.Printf("[hls] live session %s: reading the channel URL as is (no single variant: %s)", run.session.ID, reason)
			run.masterInput = liveHLSMaybeMaster(reason)
		}
	}

	// The timeshift backlog reads the source itself, not the relay below (which ends with this run).
	run.backlogInput = run.inputArg

	if picked {
		// FFmpeg reads the picked variant through a relay that gives every segment one stream
		// layout (hlsrelay.StartNormalized): stitched ads move the streams to other PIDs.
		relay, err := startLiveHLSLayoutRelay(run.ctx, run.inputArg, run.inputHeaders)
		if err != nil {
			log.Printf("[hls] live session %s: reading the variant without the layout relay: %v", run.session.ID, err)
		} else {
			defer relay.Close()
			run.inputArg = relay.URL
		}
	}
	if run.buildLiveFFmpegCommand() {
		return run.ret0
	}

	if run.proxyBody != nil {
		// Own the copier so Cmd.Wait does not join a Read blocked on a silent
		// source after the encoder exits or is killed by the watchdog. Close the
		// body before joining, releasing the connection (or this session's share
		// of it) before the supervisor restarts.
		stdin, err := run.cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("create live input pipe: %w", err)
		}
		inputDone := make(chan struct{})
		go func() {
			defer close(inputDone)
			_, _ = io.Copy(stdin, run.proxyBody)
			_ = stdin.Close()
		}()
		defer func() {
			_ = run.proxyBody.Close()
			_ = stdin.Close()
			<-inputDone
		}()
	}
	if run.runLiveFFmpeg() {
		return run.ret0
	}
	return run.ret0
}

// liveTranscodeRun carries what the phases of startLiveTranscoding share.
type liveTranscodeRun struct {
	m                *HLSManager
	ctx              context.Context
	session          *HLSSession
	resumeFrom       int
	playlistPath     string
	segmentPattern   string
	proxyBody        io.ReadCloser
	inputArg         string
	inputHeaders     map[string]string
	sharedInput      bool
	encodeVideo      bool
	webCopyTarget    bool
	copyVideo        bool
	noVideoEncode    bool
	webDecided       bool
	webCheckAnswered bool
	hlsInput         bool
	masterInput      bool
	backlogInput     string
	startNumber      int
	cmd              *exec.Cmd
	ret0             error
}
