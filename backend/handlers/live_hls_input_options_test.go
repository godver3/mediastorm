package handlers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// `ffmpeg -hide_banner -h demuxer=hls` of Debian bookworm's FFmpeg 5.1.9: the extension checks
// are backported, -seg_max_retry is not.
const hlsDemuxerHelpFFmpeg51 = `Demuxer hls [Apple HTTP Live Streaming]:
hls demuxer AVOptions:
  -live_start_index  <int>        .D......... segment index to start live streams at (negative values are from the end) (from INT_MIN to INT_MAX) (default -3)
  -prefer_x_start    <boolean>    .D......... prefer to use #EXT-X-START if it's in playlist instead of live_start_index (default false)
  -allowed_extensions <string>     .D......... List of file extensions that hls is allowed to access (default "3gp,aac,avi,ac3,eac3,flac,mkv,m3u8,m4a,m4s,m4v,mpg,mov,mp2,mp3,mp4,mpeg,mpegts,ogg,ogv,oga,ts,vob,vtt,wav,webvtt,cmfv,cmfa,ec3,fmp4")
  -allowed_segment_extensions <string>     .D......... List of file extensions that hls is allowed to access (default "3gp,aac,avi,ac3,eac3,flac,mkv,m3u8,m4a,m4s,m4v,mpg,mov,mp2,mp3,mp4,mpeg,mpegts,ogg,ogv,oga,ts,vob,vtt,wav,webvtt,cmfv,cmfa,ec3,fmp4,html")
  -extension_picky   <boolean>    .D......... Be picky with all extensions matching (default true)
  -max_reload        <int>        .D......... Maximum number of times a insufficient list is attempted to be reloaded (from 0 to INT_MAX) (default 100)
  -m3u8_hold_counters <int>        .D......... The maximum number of times to load m3u8 when it refreshes without new segments (from 0 to INT_MAX) (default 1000)
  -http_persistent   <boolean>    .D......... Use persistent HTTP connections (default true)
  -http_multiple     <boolean>    .D......... Use multiple HTTP connections for fetching segments (default auto)
  -http_seekable     <boolean>    .D......... Use HTTP partial requests, 0 = disable, 1 = enable, -1 = auto (default auto)
  -seg_format_options <dictionary> .D......... Set options for segment demuxer

`

// FFmpeg 7.1 also knows -seg_max_retry.
var hlsDemuxerHelpFFmpeg71 = strings.TrimRight(hlsDemuxerHelpFFmpeg51, "\n") + `
  -seg_max_retry     <int>        .D......... Maximum number of times to reload a segment on error. (from 0 to INT_MAX) (default 0)

`

// An FFmpeg 5.1 point release from before the extension-check backport.
var hlsDemuxerHelpFFmpeg51Old = removeHelpLines(hlsDemuxerHelpFFmpeg51, "-allowed_segment_extensions", "-extension_picky")

func removeHelpLines(help string, options ...string) string {
	var kept []string
	for _, line := range strings.Split(help, "\n") {
		drop := false
		for _, option := range options {
			if strings.HasPrefix(strings.TrimSpace(line), option+" ") {
				drop = true
			}
		}
		if !drop {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// stubHLSDemuxerOptions answers the option query for fake FFmpeg scripts with "no option list",
// so they get every option and are not run with `-h demuxer=hls`.
func stubHLSDemuxerOptions(t *testing.T, paths ...string) {
	t.Helper()
	p := defaultHLSDemuxerOptionProbe
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byPath == nil {
		p.byPath = make(map[string]*hlsDemuxerOptions)
	}
	for _, path := range paths {
		p.byPath[path] = &hlsDemuxerOptions{answered: true}
	}
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, path := range paths {
			delete(p.byPath, path)
		}
	})
}

type fakeHLSDemuxerHelp struct {
	mu      sync.Mutex
	outputs map[string]string
	errs    map[string]error
	calls   map[string]int
	block   chan struct{} // when set, every query waits for it
}

func (f *fakeHLSDemuxerHelp) probe() *hlsDemuxerOptionProbe {
	f.calls = make(map[string]int)
	return &hlsDemuxerOptionProbe{help: func(_ context.Context, path string) (string, error) {
		if f.block != nil {
			<-f.block
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls[path]++
		return f.outputs[path], f.errs[path]
	}}
}

func (f *fakeHLSDemuxerHelp) callCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

func liveArgsFor(p *hlsDemuxerOptionProbe, path string) []string {
	return p.filter(path, liveHLSInputOptions())
}

func hasSegMaxRetry(args []string) bool {
	return strings.Contains(strings.Join(args, " "), "-seg_max_retry "+liveHLSSegmentMaxRetry)
}

func TestParseFFmpegAVOptionNames(t *testing.T) {
	names := parseFFmpegAVOptionNames(hlsDemuxerHelpFFmpeg71 + `
  -some_enum         <int>        .D......... an option with named values (default auto)
     auto            -1           .D......... named value
  -some_array        [<string>]   .D......... an array option (FFmpeg 7.1+)
`)
	for _, want := range []string{"live_start_index", "allowed_extensions", "allowed_segment_extensions", "extension_picky", "seg_format_options", "seg_max_retry", "some_enum", "some_array"} {
		if !names[want] {
			t.Errorf("option %q not parsed; got %v", want, names)
		}
	}
	for _, unwanted := range []string{"auto", "hls", ""} {
		if names[unwanted] {
			t.Errorf("non-option %q parsed as an option", unwanted)
		}
	}
	if got := parseFFmpegAVOptionNames("Unknown format 'hls'.\n"); len(got) != 0 {
		t.Errorf("unknown-format output parsed as options: %v", got)
	}
	// A CRLF console still yields the names.
	if got := parseFFmpegAVOptionNames(strings.ReplaceAll(hlsDemuxerHelpFFmpeg71, "\n", "\r\n")); !got["seg_max_retry"] {
		t.Errorf("CRLF output: seg_max_retry not parsed: %v", got)
	}
}

func TestLiveHLSInputArgsFollowTheFFmpegBuild(t *testing.T) {
	all := liveHLSInputOptions()
	cases := []struct {
		name   string
		output string
		want   []string
	}{
		{"FFmpeg 7.1 gets every option", hlsDemuxerHelpFFmpeg71, all},
		{"FFmpeg 5.1 gets no seg_max_retry", hlsDemuxerHelpFFmpeg51, all[:6]},
		{"FFmpeg 5.1 without the extension checks gets only allowed_extensions", hlsDemuxerHelpFFmpeg51Old, all[:2]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeHLSDemuxerHelp{outputs: map[string]string{"/opt/ffmpeg": tc.output}}
			if got := liveArgsFor(fake.probe(), "/opt/ffmpeg"); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("args = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSupportedHLSDemuxerArgsFilterAnyList(t *testing.T) {
	fake := &fakeHLSDemuxerHelp{outputs: map[string]string{"/usr/bin/ffprobe": hlsDemuxerHelpFFmpeg51Old}}
	got := fake.probe().filter("/usr/bin/ffprobe", []string{"-allowed_extensions", "ALL", "-allowed_segment_extensions", "ALL", "-extension_picky", "0"})
	if want := []string{"-allowed_extensions", "ALL"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("filter = %q, want %q", got, want)
	}
}

func TestHLSDemuxerOptionProbeCachesPerPath(t *testing.T) {
	fake := &fakeHLSDemuxerHelp{outputs: map[string]string{
		"/usr/bin/ffmpeg":           hlsDemuxerHelpFFmpeg51,
		"/usr/lib/jellyfin-ffmpeg7": hlsDemuxerHelpFFmpeg71,
	}}
	p := fake.probe()
	for i := 0; i < 3; i++ {
		if got := liveArgsFor(p, "/usr/bin/ffmpeg"); hasSegMaxRetry(got) {
			t.Fatalf("FFmpeg 5.1 got -seg_max_retry: %q", got)
		}
		if got := liveArgsFor(p, "/usr/lib/jellyfin-ffmpeg7"); !hasSegMaxRetry(got) {
			t.Fatalf("FFmpeg 7.1 lost -seg_max_retry: %q", got)
		}
	}
	if fake.callCount("/usr/bin/ffmpeg") != 1 || fake.callCount("/usr/lib/jellyfin-ffmpeg7") != 1 {
		t.Fatalf("each FFmpeg should be asked once, calls = %v", fake.calls)
	}
}

func TestHLSDemuxerOptionProbeConcurrentFirstCallsShareOneQuery(t *testing.T) {
	fake := &fakeHLSDemuxerHelp{outputs: map[string]string{"ffmpeg": hlsDemuxerHelpFFmpeg51}, block: make(chan struct{})}
	p := fake.probe()
	var wg sync.WaitGroup
	results := make([][]string, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = liveArgsFor(p, "ffmpeg")
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(fake.block)
	wg.Wait()
	for i, got := range results {
		if hasSegMaxRetry(got) || len(got) != 6 {
			t.Fatalf("caller %d got %q", i, got)
		}
	}
	if n := fake.callCount("ffmpeg"); n != 1 {
		t.Fatalf("queries = %d, want 1", n)
	}
}

func TestHLSDemuxerOptionProbeFailureKeepsEveryOptionAndRetriesLater(t *testing.T) {
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	fake := &fakeHLSDemuxerHelp{
		outputs: map[string]string{"ffmpeg": "killed"},
		errs:    map[string]error{"ffmpeg": errors.New("signal: killed")},
	}
	p := fake.probe()
	p.now = func() time.Time { return now }
	if got := liveArgsFor(p, "ffmpeg"); !reflect.DeepEqual(got, liveHLSInputOptions()) {
		t.Fatalf("failed query: args = %q, want every option", got)
	}
	// Within the retry window the failure is remembered: no new query per tune-in.
	now = now.Add(hlsDemuxerOptionRetryAfter - time.Second)
	liveArgsFor(p, "ffmpeg")
	if n := fake.callCount("ffmpeg"); n != 1 {
		t.Fatalf("queries inside the retry window = %d, want 1", n)
	}
	// After it, the query runs again, and a good answer is kept from then on.
	fake.mu.Lock()
	delete(fake.errs, "ffmpeg")
	fake.outputs["ffmpeg"] = hlsDemuxerHelpFFmpeg51
	fake.mu.Unlock()
	now = now.Add(2 * time.Second)
	for i := 0; i < 2; i++ {
		if got := liveArgsFor(p, "ffmpeg"); hasSegMaxRetry(got) || len(got) != 6 {
			t.Fatalf("after a good query, FFmpeg 5.1 got %q", got)
		}
	}
	if n := fake.callCount("ffmpeg"); n != 2 {
		t.Fatalf("queries = %d, want 2", n)
	}
}

func TestHLSDemuxerOptionProbeNonZeroExitWithOptionListCounts(t *testing.T) {
	fake := &fakeHLSDemuxerHelp{
		outputs: map[string]string{"ffmpeg": hlsDemuxerHelpFFmpeg51},
		errs:    map[string]error{"ffmpeg": errors.New("exit status 1")},
	}
	p := fake.probe()
	for i := 0; i < 2; i++ {
		if got := liveArgsFor(p, "ffmpeg"); hasSegMaxRetry(got) || len(got) != 6 {
			t.Fatalf("args = %q", got)
		}
	}
	if n := fake.callCount("ffmpeg"); n != 1 {
		t.Fatalf("queries = %d, want 1", n)
	}
}

func TestHLSDemuxerOptionProbeWithoutOptionListKeepsEveryOption(t *testing.T) {
	fake := &fakeHLSDemuxerHelp{outputs: map[string]string{"ffmpeg": "Unknown format 'hls'.\n"}}
	p := fake.probe()
	for i := 0; i < 2; i++ {
		if got := liveArgsFor(p, "ffmpeg"); !reflect.DeepEqual(got, liveHLSInputOptions()) {
			t.Fatalf("args = %q, want every option", got)
		}
	}
	if n := fake.callCount("ffmpeg"); n != 1 {
		t.Fatalf("queries = %d, want 1", n)
	}
}

func TestHLSDemuxerOptionQueryHonoursTimeoutForWrapperScripts(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	// A wrapper that leaves a child holding stdout/stderr: without WaitDelay the query would
	// wait for the child, not the deadline.
	script := filepath.Join(t.TempDir(), "ffmpeg-wrapper.sh")
	if err := os.WriteFile(script, []byte("#!"+sh+"\nsleep 30 &\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := ffmpegHLSDemuxerHelp(ctx, script); err == nil {
		t.Fatal("hanging query reported success")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("query took %v despite a 200ms deadline", elapsed)
	}
}

// TestLiveHLSInputArgsAcceptedByRealFFmpeg reads a local HLS stream with the options the query
// picks for the ffmpeg and ffprobe on PATH: an option the build does not know would abort it.
func TestLiveHLSInputArgsAcceptedByRealFFmpeg(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found")
	}
	dir := t.TempDir()
	playlist := filepath.Join(dir, "live.m3u8")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x90:rate=10:duration=2",
		"-c:v", "mpeg2video", "-f", "hls", "-hls_time", "1", "-hls_list_size", "0", playlist).CombinedOutput(); err != nil {
		t.Fatalf("writing test HLS stream: %v\n%s", err, out)
	}

	p := &hlsDemuxerOptionProbe{help: ffmpegHLSDemuxerHelp}
	args := append([]string{"-hide_banner", "-loglevel", "error", "-protocol_whitelist", "file,crypto"}, liveArgsFor(p, ffmpeg)...)
	args = append(args, "-i", playlist, "-f", "null", "-")
	if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %q: %v\n%s", args, err, out)
	}
	t.Logf("ffmpeg HLS input args: %q", liveArgsFor(p, ffmpeg))

	if ffprobe, err := exec.LookPath("ffprobe"); err == nil {
		args := append([]string{"-v", "error"}, p.filter(ffprobe, []string{"-allowed_extensions", "ALL", "-allowed_segment_extensions", "ALL", "-extension_picky", "0"})...)
		args = append(args, "-select_streams", "v", "-show_entries", "stream=codec_name", "-of", "csv=p=0", playlist)
		if out, err := exec.Command(ffprobe, args...).CombinedOutput(); err != nil || !strings.Contains(string(out), "mpeg2video") {
			t.Fatalf("ffprobe %q: %v\n%s", args, err, out)
		}
	}
}
