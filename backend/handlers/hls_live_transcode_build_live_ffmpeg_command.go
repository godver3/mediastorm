package handlers

import (
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"novastream/internal/netproxy"
	"novastream/internal/requestsecurity"
)

func (run *liveTranscodeRun) buildLiveFFmpegCommand() (done bool) {
	if proxyURL := strings.TrimSpace(run.session.LiveTuning.ProxyURL); proxyURL != "" && run.inputArg == run.session.Path && run.proxyBody == nil {
		client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{ResponseHeaderTimeout: 15 * time.Second}, proxyURL)
		if err != nil {
			run.ret0 = fmt.Errorf("create proxied live client: %w", err)
			return true
		}
		req, err := http.NewRequestWithContext(run.ctx, http.MethodGet, run.session.Path, nil)
		if err != nil {
			run.ret0 = fmt.Errorf("prepare proxied live request: %w", err)
			return true
		}
		req.Header.Set("User-Agent", liveStreamUserAgent)
		applyRequestHeaders(req.Header, run.session.LiveTuning.RequestHeaders)
		resp, err := client.Do(req)
		if err != nil {
			run.ret0 = fmt.Errorf("open proxied live stream: %w", err)
			return true
		}
		if resp.StatusCode >= http.StatusBadRequest {
			resp.Body.Close()
			run.ret0 = fmt.Errorf("proxied live stream returned status %d", resp.StatusCode)
			return true
		}
		run.proxyBody = resp.Body
		run.inputArg = "pipe:0"
		log.Printf("[hls] live session %s: streaming upstream via proxy %s", run.session.ID, requestsecurity.URLForLog(proxyURL))
	}

	// A web session reading its input by URL checks the source's video before FFmpeg starts; one
	// fed through a pipe that was not peeked above (a proxy) keeps the encode.
	if run.webCopyTarget && !run.webDecided && run.proxyBody == nil && !run.noVideoEncode {
		// The channel URL is read directly only where FFmpeg would read it directly too.
		masterURL := run.session.Path
		if strings.TrimSpace(run.session.LiveTuning.ProxyURL) != "" {
			masterURL = ""
		}
		run.copyVideo, run.webCheckAnswered = run.m.liveWebVideoCopy(run.ctx, run.session.ID, masterURL, run.session.LiveTuning.RequestHeaders, run.inputArg, run.inputHeaders, run.hlsInput)
	}
	if run.webCopyTarget {
		run.session.mu.Lock()
		if run.session.webVideoCopyDecided {
			// Kept from an earlier run, or a switch to the encode that came meanwhile.
			run.copyVideo = run.session.webVideoCopy
		} else if run.webCheckAnswered {
			run.session.webVideoCopy, run.session.webVideoCopyDecided = run.copyVideo, true
		}
		// A probe that failed decided "encode" too (liveWebVideoCopy), so a restart does not probe
		// again; only a peek that found no codec leaves the decision to the next run.
		run.session.mu.Unlock()
	}
	if run.noVideoEncode {
		run.copyVideo, run.encodeVideo = true, false
	}

	// Build FFmpeg args optimized for live input
	args := []string{}
	if run.proxyBody == nil {
		// -nostdin only matters when not feeding the input over stdin.
		args = append(args, "-nostdin")
	}
	protocols := "file,http,https,pipe,tcp,tls,crypto,udp,rtp,rtmp"
	if run.session.LiveTuning.HDHomeRunInput {
		protocols = "pipe"
	}
	args = append(args,
		"-y",
		"-loglevel", "warning",
		"-protocol_whitelist", protocols,
	)

	// Apply probe/analyze settings (these mirror StreamChannel in live.go)
	if run.session.LiveTuning.ProbeSizeMB > 0 {
		args = append(args, "-probesize", fmt.Sprintf("%d", run.session.LiveTuning.ProbeSizeMB*1024*1024))
	}
	if run.session.LiveTuning.AnalyzeDurationSec > 0 {
		args = append(args, "-analyzeduration", fmt.Sprintf("%d", run.session.LiveTuning.AnalyzeDurationSec*1000000))
	}

	// Low latency mode: reduce buffering
	if run.session.LiveTuning.LowLatency {
		args = append(args, "-fflags", "+genpts+nobuffer+discardcorrupt", "-flags", "+low_delay")
	} else {
		args = append(args, "-fflags", "+genpts+discardcorrupt")
	}

	// HTTP-specific input options (User-Agent, reconnection) only apply when
	// ffmpeg reads the provider URL directly. On the proxied path the input is
	// pipe:0 and these options are rejected ("Option reconnect not found").
	if run.proxyBody == nil {
		if !hasRequestHeader(run.inputHeaders, "User-Agent") {
			args = append(args, "-user_agent", liveStreamUserAgent)
		}
		args = append(args,
			"-rw_timeout", "30000000",
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "5",
		)
		if headerArg := ffmpegHeadersArg(run.inputHeaders); headerArg != "" {
			args = append(args, "-headers", headerArg)
		}
		// These are HLS-demuxer-private options. Some Stremio/live providers proxy
		// HLS segments through signed URLs without .ts/.m4s extensions, which the
		// HLS demuxer rejects by default. Only apply them for actual .m3u8 inputs —
		// for a direct MPEG-TS (.ts) input the mpegts demuxer is selected and these
		// options abort the command ("Option ... not found").
		if run.hlsInput {
			args = append(args,
				"-allowed_extensions", "ALL",
				"-allowed_segment_extensions", "ALL",
				"-extension_picky", "0",
				"-seg_max_retry", liveHLSSegmentMaxRetry,
			)
		}
	}

	if run.session.LiveTuning.HDHomeRunInput || run.sharedInput {
		args = append(args, "-f", "mpegts")
	}
	run.startNumber = run.resumeFrom
	if run.resumeFrom == 0 && run.session.isTimeshiftSession() && !run.session.LiveTuning.NoTimeshiftBacklog && run.copyVideo && !run.encodeVideo &&
		run.hlsInput && run.proxyBody == nil && !run.session.LiveTuning.HDHomeRunInput && run.session.LiveProvider != "stremio" &&
		strings.TrimSpace(run.session.LiveTuning.ProxyURL) == "" {
		// The part of the source's own DVR window the timeshift window covers (hls_live_backlog.go);
		// the live encode then starts with the source segment after it.
		var liveStartIndex int
		run.startNumber, liveStartIndex = run.m.prepareLiveBacklog(run.ctx, run.session, run.session.Path, run.backlogInput, run.inputHeaders)
		if liveStartIndex < 0 {
			args = append(args, "-live_start_index", strconv.Itoa(liveStartIndex))
		}
	} else if run.resumeFrom > 0 && run.hlsInput && run.proxyBody == nil {
		// A first run that died before writing a live segment: start after the backlog again.
		if liveStartIndex := run.m.liveBacklogRestartStartIndex(run.ctx, run.session, run.resumeFrom); liveStartIndex < 0 {
			args = append(args, "-live_start_index", strconv.Itoa(liveStartIndex))
		}
	}
	args = append(args, "-i", run.inputArg)
	// Audio transcoding disabled server-wide: the channel's audio is copied, except with a
	// timeshift window, which keeps its uniform stereo AAC (a channel's audio changes between
	// programmes; one rewindable playlist must not change codec).
	keepAudio := run.m.audioTranscodingDisabled() && !run.session.LiveTuning.AllowAudioEncode && run.session.LiveTuning.TimeshiftWindow <= 0
	run.session.mu.Lock()
	if run.copyVideo && run.encodeVideo {
		run.session.VideoEncoder = "libx264"
		run.session.outputPlan = &HLSOutputPlan{Live: true, Encoder: "libx264", VideoCodec: "h264", AudioCodec: "aac"}
		log.Printf("[hls] live session %s: MPEG-2 tuner video for an HLS client (video=libx264 audio=aac)", run.session.ID)
	} else if run.copyVideo {
		run.session.VideoEncoder = "copy"
		recordLiveOutputPlan(run.session, true)
		audioMode := "copy"
		if run.session.LiveTuning.TimeshiftWindow > 0 || run.webCopyTarget {
			audioMode = "aac"
			run.session.outputPlan.AudioCopied = false
			run.session.outputPlan.AudioCodec = "aac"
		}
		log.Printf("[hls] live session %s: using native transmux mode (video=copy audio=%s target=%q)", run.session.ID, audioMode, run.session.PlaybackTarget)
	} else {
		run.session.VideoEncoder = "libx264"
		recordLiveOutputPlan(run.session, false)
		log.Printf("[hls] live session %s: using compatibility transcode mode (video=libx264 audio=aac target=%q)", run.session.ID, run.session.PlaybackTarget)
	}
	if keepAudio && run.session.outputPlan != nil {
		run.session.outputPlan.AudioCopied, run.session.outputPlan.AudioCodec = true, ""
	}
	run.session.mu.Unlock()
	outputArgs := liveHLSOutputArgsFor(run.copyVideo, run.segmentPattern, run.playlistPath, run.startNumber)
	if run.encodeVideo {
		outputArgs = liveVideoEncodeArgs(outputArgs)
	} else if run.copyVideo && run.webCopyTarget && !keepAudio {
		// Browsers cannot play AC-3/MP2 or reliably multichannel AAC.
		outputArgs = liveStereoAACAudio(outputArgs)
	}
	if keepAudio {
		outputArgs = liveCopyAudio(outputArgs)
	}
	outputArgs = applyTimeshiftAudio(applyTimeshiftListSize(outputArgs, run.session.LiveTuning.TimeshiftWindow), run.session.LiveTuning.TimeshiftWindow)
	args = append(args, outputArgs...)

	log.Printf("[hls] live session %s: starting FFmpeg with args: %v", run.session.ID, args)

	run.cmd = exec.CommandContext(run.ctx, run.m.ffmpegPath, args...)
	run.cmd.Dir = run.session.OutputDir
	return false
}
