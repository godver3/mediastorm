package handlers

import (
	"context"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// liveHLSSegmentMaxRetry is FFmpeg's HLS-demuxer -seg_max_retry for live HLS inputs. The
// default (0) skips a segment on its first failed fetch; providers that answer the odd
// segment with 502/503 under load then never get past startup.
const liveHLSSegmentMaxRetry = "3"

const (
	// hlsDemuxerOptionQueryTimeout bounds one `-h demuxer=hls` run; a working FFmpeg answers
	// in well under a second.
	hlsDemuxerOptionQueryTimeout = 5 * time.Second
	// hlsDemuxerOptionRetryAfter is how long a failed query is remembered, so that a broken or
	// hanging binary does not cost every tune-in another timeout.
	hlsDemuxerOptionRetryAfter = 30 * time.Second
)

// liveHLSInputArgs returns the HLS-demuxer-private input options for a live .m3u8 input read
// by the FFmpeg at ffmpegPath, without the ones that FFmpeg does not know. FFmpeg aborts the
// whole command on an unknown input option ("Option seg_max_retry not found"), and the options
// arrived in different releases: -seg_max_retry in FFmpeg 6.0, -allowed_segment_extensions and
// -extension_picky in 7.1 (backported to some 5.1/6.1/7.0 point releases). A build without
// the extension checks does not need the options that relax them.
func liveHLSInputArgs(ffmpegPath string) []string {
	return supportedHLSDemuxerArgs(ffmpegPath, liveHLSInputOptions()...)
}

// liveHLSInputOptions are the options liveHLSInputArgs passes, as name/value pairs.
func liveHLSInputOptions() []string {
	return []string{
		"-allowed_extensions", "ALL",
		"-allowed_segment_extensions", "ALL",
		"-extension_picky", "0",
		"-seg_max_retry", liveHLSSegmentMaxRetry,
	}
}

// supportedHLSDemuxerArgs keeps the name/value pairs of HLS demuxer options that the FFmpeg
// tool at path (ffmpeg or ffprobe) knows.
func supportedHLSDemuxerArgs(path string, pairs ...string) []string {
	return defaultHLSDemuxerOptionProbe.filter(path, pairs)
}

var defaultHLSDemuxerOptionProbe = &hlsDemuxerOptionProbe{help: ffmpegHLSDemuxerHelp}

// hlsDemuxerOptionProbe asks an FFmpeg tool once which options its HLS demuxer takes and
// keeps the answer per path.
type hlsDemuxerOptionProbe struct {
	help func(ctx context.Context, path string) (string, error)
	now  func() time.Time // nil: time.Now

	mu     sync.Mutex
	byPath map[string]*hlsDemuxerOptions
}

type hlsDemuxerOptions struct {
	mu       sync.Mutex // held across this path's query: concurrent first tune-ins wait for one run
	answered bool
	known    map[string]bool // nil when the tool lists no options: filter nothing
	failedAt time.Time
}

func (p *hlsDemuxerOptionProbe) filter(path string, pairs []string) []string {
	known := p.options(path)
	if known == nil {
		return append([]string(nil), pairs...)
	}
	kept := make([]string, 0, len(pairs))
	for i := 0; i+1 < len(pairs); i += 2 {
		if known[strings.TrimPrefix(pairs[i], "-")] {
			kept = append(kept, pairs[i], pairs[i+1])
		}
	}
	return kept
}

func (p *hlsDemuxerOptionProbe) entry(path string) *hlsDemuxerOptions {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byPath == nil {
		p.byPath = make(map[string]*hlsDemuxerOptions)
	}
	e := p.byPath[path]
	if e == nil {
		e = &hlsDemuxerOptions{}
		p.byPath[path] = e
	}
	return e
}

func (p *hlsDemuxerOptionProbe) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// options returns the HLS demuxer's option names, or nil when they are unknown; the caller then
// passes every option, as before the query existed. A failed query is tried again after
// hlsDemuxerOptionRetryAfter.
func (p *hlsDemuxerOptionProbe) options(path string) map[string]bool {
	e := p.entry(path)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.answered {
		return e.known
	}
	if !e.failedAt.IsZero() && p.clock().Sub(e.failedAt) < hlsDemuxerOptionRetryAfter {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), hlsDemuxerOptionQueryTimeout)
	defer cancel()
	output, err := p.help(ctx, path)
	known := parseFFmpegAVOptionNames(output)
	if err != nil && (ctx.Err() != nil || len(known) == 0) {
		// A non-zero exit with a full option list still answers the question.
		e.failedAt = p.clock()
		log.Printf("[live] FFmpeg HLS demuxer option query failed, passing all HLS input options for %s: ffmpeg=%q error=%v output=%q",
			hlsDemuxerOptionRetryAfter, path, err, compactProbeOutput(output))
		return nil
	}
	e.answered = true
	if len(known) == 0 {
		// No option list at all (e.g. a build without the HLS demuxer): nothing to filter by.
		log.Printf("[live] FFmpeg lists no HLS demuxer options, passing all HLS input options: ffmpeg=%q output=%q",
			path, compactProbeOutput(output))
		return nil
	}
	e.known = known
	var missing []string
	wanted := liveHLSInputOptions()
	for i := 0; i < len(wanted); i += 2 {
		if name := strings.TrimPrefix(wanted[i], "-"); !known[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		log.Printf("[live] FFmpeg HLS demuxer lacks %s; live HLS inputs run without them: ffmpeg=%q",
			strings.Join(missing, ", "), path)
	}
	return known
}

func ffmpegHLSDemuxerHelp(ctx context.Context, path string) (string, error) {
	cmd := exec.CommandContext(ctx, path, "-hide_banner", "-h", "demuxer=hls")
	// A wrapper script whose child keeps the pipe open must not hold the caller past the timeout.
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return string(output), err
}

// parseFFmpegAVOptionNames reads the option names out of `ffmpeg -h demuxer=…` output, whose
// option lines look like "  -seg_max_retry      <int>        .D......... Maximum number…"
// (array options, from FFmpeg 7.1: "[<string>]"). Lines of named constants ("     ALL   …")
// have no leading dash and are skipped.
func parseFFmpegAVOptionNames(output string) map[string]bool {
	names := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[0], "-") {
			continue
		}
		if !strings.HasPrefix(fields[1], "<") && !strings.HasPrefix(fields[1], "[<") {
			continue
		}
		if name := strings.TrimPrefix(fields[0], "-"); name != "" {
			names[name] = true
		}
	}
	return names
}
