package handlers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRun is what the stand-in for FFmpeg does when it is started: it makes
// segments of a length and may lose its source then.
type fakeRun struct {
	segments int
	seconds  float64
	fails    bool
}

const fakeFFmpegName = "fake-ffmpeg"

// init turns the test binary into FFmpeg if it is started under that name.
func init() {
	if !strings.HasPrefix(filepath.Base(os.Args[0]), fakeFFmpegName) {
		return
	}
	args := os.Args[1:]
	first, found := 0, false
	for i, arg := range args {
		if arg == "-start_number" {
			_, _ = fmt.Sscan(args[i+1], &first)
			found = true
		}
	}
	if !found { // asked for its abilities
		os.Exit(0)
	}
	dir := filepath.Dir(os.Args[0])
	starts, _ := os.ReadFile(filepath.Join(dir, "starts"))
	plan, _ := os.ReadFile(filepath.Join(dir, "plan"))
	var run fakeRun
	_, _ = fmt.Sscan(strings.Split(string(plan), "\n")[strings.Count(string(starts), "\n")], &run.segments, &run.seconds, &run.fails)
	_ = os.WriteFile(filepath.Join(dir, "starts"), fmt.Appendf(starts, "%d\n", first), 0o600)

	playlist := args[len(args)-1]
	list := "#EXTM3U\n"
	for i := range run.segments {
		name := fmt.Sprintf("segment%d.ts", first+i)
		_ = os.WriteFile(filepath.Join(filepath.Dir(playlist), name), []byte("x"), 0o600)
		list += fmt.Sprintf("#EXTINF:%f,\n%s\n", run.seconds, name)
	}
	if run.segments > 0 {
		_ = os.WriteFile(playlist, []byte(list), 0o600)
	}
	if run.fails { // the session kills it for that
		fmt.Fprintln(os.Stderr, "Connection reset by peer")
		time.Sleep(20 * time.Second)
	}
	os.Exit(0)
}

// fakeFFmpeg returns the path of a stand-in that follows plan, and a function
// that returns the first segment of every run.
func fakeFFmpeg(t *testing.T, plan ...fakeRun) (path string, starts func() string) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, fakeFFmpegName)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Symlink(self, path) != nil && os.Link(self, path) != nil {
		in, err := os.Open(self)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o700)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var lines strings.Builder
	for _, run := range plan {
		fmt.Fprintln(&lines, run.segments, run.seconds, run.fails)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan"), []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, func() string {
		made, _ := os.ReadFile(filepath.Join(dir, "starts"))
		return strings.Join(strings.Fields(string(made)), " ")
	}
}

// Every run goes on where the one before it stopped.
func TestRecoveryGoesOnWhereTheRunStopped(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cast     bool
		duration float64
		stale    bool // a run before a seek has left a segment further on
		plan     []fakeRun
		starts   string
		offset   float64 // of the last run
	}{
		{"encoded", false, 30, false, []fakeRun{{5, 2, true}, {5, 2, true}, {5, 2, false}}, "0 5 10", 20},
		{"copied, cut at keyframes", false, 60, false, []fakeRun{{2, 10, true}, {2, 10, true}, {2, 10, false}}, "0 2 4", 30}, // from 20 s on, the first segment of a run does not count
		{"copied, fails at the end", false, 60, false, []fakeRun{{6, 10, true}}, "0", 0},
		{"nothing made at first", false, 30, false, []fakeRun{{0, 0, true}, {15, 2, false}}, "0 0", 0},
		{"cast", true, 30, false, []fakeRun{{5, 2, true}, {5, 2, true}, {5, 2, false}}, "0 5 10", 20},
		{"cast after a seek back", true, 200, true, []fakeRun{{5, 2, true}, {95, 2, false}}, "0 5", 10},
		{"cast after a seek back, nothing made", true, 200, true, []fakeRun{{0, 0, true}, {100, 2, false}}, "0 0", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ffmpeg, starts := fakeFFmpeg(t, tc.plan...)
			m := NewHLSManager(t.TempDir(), ffmpeg, "", &droppingFile{data: film(9000)})
			defer m.Shutdown()
			session := pipeSession(t, m, tc.duration)
			session.Path = "/movies/film.ts"
			if tc.name == "encoded" {
				session.ProbeData.VideoCodec = "mpeg4"
			}
			if tc.cast {
				session.CastMode, session.PlaybackTarget = true, "cast"
			}
			if tc.stale {
				old, before := filepath.Join(session.OutputDir, "segment50.ts"), time.Now().Add(-time.Minute)
				if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(old, before, before); err != nil {
					t.Fatal(err)
				}
			}
			_ = m.startTranscoding(context.Background(), session, false)
			if got := starts(); got != tc.starts || session.TranscodingOffset != tc.offset {
				t.Errorf("runs began with segments %s, the last one at %.0f s; want %s at %.0f s", got, session.TranscodingOffset, tc.starts, tc.offset)
			}
		})
	}
}

// FFmpeg may exit, or be killed, while its source is being opened again.
func TestFFmpegThatExitsWhileItsSourceIsGone(t *testing.T) {
	ffmpeg, _ := fakeFFmpeg(t, fakeRun{segments: 3, seconds: 2})
	m := NewHLSManager(t.TempDir(), ffmpeg, "", &droppingFile{data: film(9000), drops: []int{0}, hangs: true})
	defer m.Shutdown()
	session := pipeSession(t, m, 6)
	done := make(chan error, 1)
	go func() { done <- m.startTranscoding(context.Background(), session, false) }()
	select {
	case err := <-done:
		if err != nil || session.sourceHealthSnapshot(time.Now()).RecoveryExhausted {
			t.Errorf("%v, exhausted %v", err, session.sourceHealthSnapshot(time.Now()).RecoveryExhausted)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the run still waits for the source")
	}
}

// A seek begins a new timeline, whatever number a recovery had reached.
func TestSeekAfterARecoveryBeginsWithSegmentZero(t *testing.T) {
	ffmpeg, starts := fakeFFmpeg(t, fakeRun{segments: 5, seconds: 2})
	m := NewHLSManager(t.TempDir(), ffmpeg, "", &droppingFile{data: film(9000)})
	defer m.Shutdown()
	session := pipeSession(t, m, 60)
	session.Path, session.CastMode, session.PlaybackTarget = "/movies/film.ts", true, "cast"
	session.SegmentStartNumber = 7
	m.Seek(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/seek?time=50", nil), session.ID)
	for deadline := time.Now().Add(20 * time.Second); starts() == "" && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if got := starts(); got != "0" {
		t.Errorf("the run after the seek began with segment %q", got)
	}
}

// Copied video goes on without a gap, although FFmpeg can only begin with a
// keyframe. Less than what lies between two of them may come twice.
func TestRecoveryOfCopiedVideoLosesNothingE2E(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	const frames, interval = 1500, 250
	hashes := func(t *testing.T, file string) (sums []string) {
		out, err := exec.Command("ffmpeg", "-loglevel", "error", "-i", file, "-map", "0:v", "-fps_mode", "passthrough", "-f", "framemd5", "-").Output()
		if err != nil {
			t.Fatalf("decode %s: %v", filepath.Base(file), err)
		}
		for line := range strings.Lines(string(out)) {
			if !strings.HasPrefix(line, "#") {
				sums = append(sums, strings.TrimSpace(line[strings.LastIndex(line, ",")+1:]))
			}
		}
		return sums
	}
	master := filepath.Join(t.TempDir(), "film.mkv")
	if out, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "60", "-c:v", "libx264", "-preset", "veryfast", "-bf", "3", "-b:v", "1M", "-minrate", "1M", "-maxrate", "1M", "-bufsize", "1M", "-g", "250", "-keyint_min", "250", "-sc_threshold", "0", "-c:a", "aac", master).CombinedOutput(); err != nil {
		t.Fatalf("make the film: %v\n%s", err, out)
	}
	position := map[string]int{}
	for i, sum := range hashes(t, master) {
		position[sum] = i
	}
	if len(position) != frames {
		t.Fatalf("%d different frames", len(position))
	}
	for _, tc := range []struct {
		ext   string
		start float64   // where the session starts
		late  float64   // how much later than the sound the picture begins
		cuts  []float64 // where the source ends for one run after the other, of 1
	}{
		{".mkv", 0, 0, []float64{0.27}},
		{".mkv", 0, 0, []float64{0.75}},
		{".mkv", 0, 0.15, []float64{0.42, 0.75}},
		{".mkv", 0, 0.5, []float64{0.42, 0.75}},
		{".mkv", 12, 0, []float64{0.75}},
		{".mkv", 30, 0, []float64{0.8}},
		{".mkv", 30.1, 0, []float64{0.8}},
		{".mkv", 35, 0, []float64{0.8}},
		{".mp4", 0, 0, []float64{0.27}},
		{".mp4", 0, 0, []float64{0.75}},
		{".mp4", 0, 0.4, []float64{0.42, 0.75}},
		{".mp4", 30, 0, []float64{0.8}},
		{".mp4", 35, 0, []float64{0.8}},
		{".ts", 0, 0, []float64{0.27}},
		{".ts", 0, 0, []float64{0.42, 0.75}},
		{".ts", 30, 0, []float64{0.8}},
	} {
		t.Run(fmt.Sprintf("%s from %.1f, picture %.2f late, cut at %v", tc.ext, tc.start, tc.late, tc.cuts), func(t *testing.T) {
			if runtime.GOOS != "windows" { // there FFmpeg puts every init.mp4 into the same folder
				t.Parallel()
			}
			film := filepath.Join(t.TempDir(), "film"+tc.ext)
			if out, err := exec.Command("ffmpeg", "-loglevel", "error", "-itsoffset", fmt.Sprint(tc.late), "-i", master, "-i", master,
				"-map", "0:v", "-map", "1:a", "-c", "copy", "-movflags", "+faststart", film).CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			whole, err := os.ReadFile(film)
			if err != nil {
				t.Fatal(err)
			}
			var run atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start, now := 0, int(run.Load())
				_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &start)
				if now >= len(tc.cuts) || start > len(whole)*9/10 { // or it is the index
					http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(whole))
					return
				}
				cut := int(float64(len(whole)) * tc.cuts[now])
				if start >= cut {
					http.Error(w, "gone", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(whole)-1, len(whole)))
				w.Header().Set("Content-Length", strconv.Itoa(len(whole)-start))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(whole[start:cut])
				panic(http.ErrAbortHandler)
			}))
			defer server.Close()
			m := NewHLSManager(t.TempDir(), "ffmpeg", "", directCastTestProvider{server.URL + "/film" + tc.ext})
			defer m.Shutdown()
			session := pipeSession(t, m, frames/25)
			session.Path, session.OriginalPath = "/movies/film"+tc.ext, "/webdav/movies/film"+tc.ext
			session.ProbeData.MPEGTS = tc.ext == ".ts"
			session.StartOffset, session.TranscodingOffset, session.ActualStartOffset = tc.start, tc.start, tc.start
			done := make(chan error, 1)
			go func() { done <- m.startTranscoding(context.Background(), session, false) }()
			for ; len(done) == 0; time.Sleep(20 * time.Millisecond) {
				session.mu.RLock()
				run.Store(int32(session.RecoveryAttempts))
				session.mu.RUnlock()
			}
			if err := <-done; err != nil || session.RecoveryAttempts != len(tc.cuts) {
				t.Fatalf("%v, %d recoveries", err, session.RecoveryAttempts)
			}

			t.Logf("goes on at %.2f s", session.TranscodingOffset)
			seen := map[int]bool{}
			begin, next := -1, 0
			for number := 0; ; number++ {
				segments, _ := filepath.Glob(filepath.Join(session.OutputDir, fmt.Sprintf("segment%d.*", number)))
				if len(segments) == 0 {
					break
				}
				media, err := os.ReadFile(filepath.Join(session.OutputDir, "init.mp4"))
				if err != nil { // FFmpeg for Windows looks for a slash in the path
					media, _ = os.ReadFile("init.mp4")
				}
				segment, err := os.ReadFile(segments[0])
				if err != nil {
					t.Fatal(err)
				}
				media = append(media, segment...)
				joined := filepath.Join(t.TempDir(), "joined")
				if err := os.WriteFile(joined, media, 0o600); err != nil {
					t.Fatal(err)
				}
				// The last pictures of a segment that was cut short may be spoilt.
				for i, sum := range hashes(t, joined) {
					at, known := position[sum]
					if begin < 0 {
						begin, next = at, at
					}
					if i == 0 && (!known || at > next || at <= next-3*interval) {
						t.Errorf("segment %d goes on with frame %d after %d", number, at, next-1)
					}
					if known {
						seen[at] = true
						next = at + 1
					}
				}
			}
			if at := int(tc.start * 25); begin < at-2*interval || begin > at+interval {
				t.Errorf("begins with frame %d", begin)
			}
			for at := begin; at < frames; at++ {
				if !seen[at] {
					t.Fatalf("frame %d is missing", at)
				}
			}
		})
	}
}
