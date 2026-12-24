package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"novastream/services/streaming"
)

func init() { pipeReopenPause = 5 * time.Millisecond }

var errSourceDropped = errors.New("source dropped")

// droppingFile is a source without a direct URL, so HLS sessions read it
// through a pipe. Reads break off at the bytes in drops, each once.
type droppingFile struct {
	data []byte

	mu      sync.Mutex
	drops   []int
	refuse  int     // how many attempts to open it again fail
	status  int     // with this status instead of an error, if set
	page    string  // and this body
	hangs   bool    // attempts to open it again get no answer
	clean   bool    // a break looks like the end
	claims  int     // the size it says it has, if not that of data
	starts  []int64 // where it was opened, besides probes and headers
	closed  int
	whole   bool // it knows no ranges
	unsized bool // it does not say its size
}

func (f *droppingFile) Stream(ctx context.Context, req streaming.Request) (*streaming.Response, error) {
	if req.Method == http.MethodHead {
		return &streaming.Response{Body: http.NoBody, ContentLength: int64(len(f.data))}, nil
	}
	if strings.HasPrefix(req.RangeHeader, "bytes=0-") { // a container's header
		return &streaming.Response{Body: io.NopCloser(bytes.NewReader(f.data)), ContentLength: int64(len(f.data)), Status: http.StatusPartialContent}, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	start := 0
	if req.RangeHeader != "" && !f.whole {
		_, _ = fmt.Sscanf(req.RangeHeader, "bytes=%d-", &start)
	}
	if len(f.starts) > 0 && f.hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if len(f.starts) > 0 && f.refuse > 0 {
		f.refuse--
		switch {
		case f.status == 0:
			return nil, errSourceDropped
		case f.page == "":
			return &streaming.Response{Status: f.status}, nil
		default:
			return &streaming.Response{Status: f.status, Body: io.NopCloser(strings.NewReader(f.page))}, nil
		}
	}
	f.starts = append(f.starts, int64(start))
	resp := &streaming.Response{ContentLength: int64(max(f.claims, len(f.data)) - start), Status: http.StatusOK, Headers: http.Header{}}
	if f.unsized {
		resp.ContentLength = -1
	}
	if start > 0 {
		resp.Status = http.StatusPartialContent
		resp.Headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(f.data)-1, len(f.data)))
	}
	body := io.Reader(bytes.NewReader(f.data[start:]))
	for len(f.drops) > 0 {
		at := f.drops[0]
		f.drops = f.drops[1:]
		if at >= start {
			body = bytes.NewReader(f.data[start:at])
			if !f.clean {
				body = io.MultiReader(body, &failingReader{err: errSourceDropped})
			}
			break
		}
	}
	resp.Body = &countedClose{body, f}
	return resp, nil
}

type countedClose struct {
	io.Reader
	f *droppingFile
}

func (c *countedClose) Close() error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.closed++
	return nil
}

func pipeSession(t *testing.T, m *HLSManager, duration float64) *HLSSession {
	t.Helper()
	now := time.Now()
	dir := t.TempDir()
	session := &HLSSession{
		ID: "pipe-" + filepath.Base(filepath.Dir(dir)) + filepath.Base(dir), Path: "/movies/pipe.mkv", OriginalPath: "/webdav/movies/pipe.mkv",
		OutputDir: dir, Duration: duration, PlaybackTarget: "native",
		CreatedAt: now, LastAccess: now, LastSegmentRequest: now, StreamStartTime: now,
		MinSegmentRequested: -1, MaxSegmentRequested: 1000, LastPlaybackSegment: -1, LastSegmentServed: -1,
		EarliestBufferedSegment: -1, FinalSegmentCount: -1, AudioTrackIndex: -1, SubtitleTrackIndex: -1,
		ProbeData: &UnifiedProbeResult{
			VideoCodec: "h264", HasCompatibleAudio: true,
			AudioStreams: []audioStreamInfo{{Index: 1, Codec: "aac"}},
		},
	}
	registerHLSSession(m, session)
	return session
}

// openPipe starts reading a source as a run does, from offset on.
func openPipe(t *testing.T, ctx context.Context, source *droppingFile, offset int64) (*pipeSource, *HLSSession) {
	t.Helper()
	m := NewHLSManager(t.TempDir(), "ffmpeg", "", source)
	t.Cleanup(m.Shutdown)
	tr := &transcodeRun{m: m, ctx: ctx, session: pipeSession(t, m, 60)}
	req := streaming.Request{Path: tr.session.Path, Method: http.MethodGet}
	if offset > 0 {
		req.RangeHeader = fmt.Sprintf("bytes=%d-", offset)
	}
	resp, err := source.Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	tr.pipe = newPipeSource(tr, resp, offset)
	return tr.pipe, tr.session
}

func film(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*7 + i>>8)
	}
	return data
}

func TestPipeSourceGoesOnWhereItBrokeOff(t *testing.T) {
	const mb = 1 << 20
	for _, tc := range []struct {
		name   string
		offset int
		drops  []int
		refuse int
		starts string
	}{
		{"never breaks", 0, nil, 0, "[0]"},
		{"breaks twice", 0, []int{1000, 5000}, 0, "[0 1000 5000]"},
		{"before the first byte", 0, []int{0}, 0, "[0 0]"},
		{"began in the middle", 3000, []int{4000}, 0, "[3000 4000]"},
		{"cannot be opened for a while", 0, []int{1000}, hlsMaxRecoveryAttempts - 1, "[0 1000]"},
		{"breaks again at once", 0, []int{1000, 1000, 1000}, 0, "[0 1000 1000 1000]"},
		{"breaks often, but delivers", 0, []int{mb, 2 * mb, 3 * mb, 4 * mb, 5 * mb}, 0, fmt.Sprint([]int{0, mb, 2 * mb, 3 * mb, 4 * mb, 5 * mb})},
		{"after the last byte", 0, []int{6 * mb}, 0, "[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &droppingFile{data: film(6 * mb), drops: tc.drops, refuse: tc.refuse}
			pipe, session := openPipe(t, context.Background(), source, int64(tc.offset))
			got, err := io.ReadAll(pipe)
			if err != nil || !bytes.Equal(got, source.data[tc.offset:]) {
				t.Fatalf("read %d of %d bytes, %v", len(got), len(source.data)-tc.offset, err)
			}
			_ = pipe.Close()
			if fmt.Sprint(source.starts) != tc.starts || source.closed < len(source.starts) {
				t.Errorf("opened at %v, want %s; closed %d times", source.starts, tc.starts, source.closed)
			}
			if session.sourceHealthSnapshot(time.Now()).RecoveryExhausted || pipe.tr.sourceGone() {
				t.Error("the source counts as gone")
			}
		})
	}
}

func TestPipeSourceAnswers(t *testing.T) {
	for name, source := range map[string]*droppingFile{
		"an error page for a while":  {drops: []int{1000}, refuse: 2, status: http.StatusServiceUnavailable, page: "<html>503</html>"},
		"an error without a body":    {drops: []int{1000}, refuse: 2, status: http.StatusUnauthorized},
		"breaks that look like ends": {drops: []int{1000, 5000}, clean: true},
		"a size that is too large":   {claims: 9050},
		"not beyond what it holds":   {claims: 9050, refuse: 1, status: http.StatusRequestedRangeNotSatisfiable},
	} {
		t.Run(name, func(t *testing.T) {
			source.data = film(9000)
			pipe, session := openPipe(t, context.Background(), source, 0)
			got, err := io.ReadAll(pipe)
			if err != nil || !bytes.Equal(got, source.data) {
				t.Fatalf("read %d of %d bytes, %v", len(got), len(source.data), err)
			}
			if session.sourceHealthSnapshot(time.Now()).RecoveryExhausted || pipe.tr.sourceGone() {
				t.Error("the source counts as gone")
			}
		})
	}
}

func TestPipeSourceThatIsGone(t *testing.T) {
	for name, source := range map[string]*droppingFile{
		"cannot be opened":      {data: film(9000), drops: []int{1000}, refuse: 100},
		"always breaks there":   {data: film(9000), drops: []int{1000, 1000, 1000, 1000, 1000, 1000}},
		"answers with an error": {data: film(9000), drops: []int{1000}, refuse: 100, status: http.StatusBadGateway, page: "<html>502</html>"},
		"does not know ranges":  {data: film(9000), drops: []int{1000}, whole: true},
		"has become shorter":    {data: film(9000), drops: []int{1000}, refuse: 100, status: http.StatusRequestedRangeNotSatisfiable},
		"has become empty":      {data: film(9000), drops: []int{1000, 1000, 1000, 1000, 1000}, clean: true},
	} {
		t.Run(name, func(t *testing.T) {
			pipe, session := openPipe(t, context.Background(), source, 0)
			got, err := io.ReadAll(pipe)
			if err == nil || !bytes.Equal(got, source.data[:1000]) {
				t.Fatalf("read %d bytes, %v", len(got), err)
			}
			if !session.sourceHealthSnapshot(time.Now()).RecoveryExhausted || !pipe.tr.sourceGone() {
				t.Error("the session does not know")
			}
			if _, again := pipe.Read(make([]byte, 1)); again == nil {
				t.Error("read on afterwards")
			}
		})
	}
}

// Without a size and a byte, nothing tells the end.
func TestPipeSourceRefusedBeforeItsFirstByte(t *testing.T) {
	source := &droppingFile{data: film(9000), drops: []int{0}, refuse: 100, status: http.StatusRequestedRangeNotSatisfiable, unsized: true}
	pipe, _ := openPipe(t, context.Background(), source, 0)
	if n, err := pipe.Read(make([]byte, 1)); n != 0 || err == nil || err == io.EOF || !pipe.tr.sourceGone() {
		t.Fatalf("read %d, %v", n, err)
	}
}

// A seek, an idle timeout and a stop cancel the run.
func TestPipeSourceOfACancelledRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	source := &droppingFile{data: film(9000), drops: []int{1000}}
	pipe, session := openPipe(t, ctx, source, 0)
	if _, err := io.ReadFull(pipe, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := pipe.Read(make([]byte, 1)); err == nil || len(source.starts) != 1 {
		t.Fatalf("%v, opened at %v", err, source.starts)
	}
	if session.sourceHealthSnapshot(time.Now()).RecoveryExhausted {
		t.Error("the source counts as gone")
	}
}

func TestPipeSourceThatIsCancelledWhileItOpens(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	source := &droppingFile{data: film(9000), drops: []int{0}, hangs: true}
	pipe, session := openPipe(t, ctx, source, 0)
	done := make(chan error, 1)
	go func() {
		_, err := pipe.Read(make([]byte, 1))
		done <- err
	}()
	for session.sourceHealthSnapshot(time.Now()).SourceBlockedFor < 30*time.Millisecond { // it shows as a read that waits
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err == nil || pipe.tr.sourceGone() || session.sourceHealthSnapshot(time.Now()).RecoveryExhausted {
		t.Fatalf("%v, gone %v", err, pipe.tr.sourceGone())
	}
}

// Whatever a session does with its source, breaks in it change nothing: the
// segments are the same bytes as without.
func TestHLSOfASourceThatBreaksOffE2E(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	films := map[string][]byte{}
	for _, ext := range []string{".mkv", ".ts", ".mp4", ".avi"} {
		file := filepath.Join(t.TempDir(), "film"+ext)
		args := []string{"-y", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
			"-t", "60", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "1M", "-minrate", "1M", "-maxrate", "1M", "-bufsize", "1M", "-g", "75", "-c:a", "aac"}
		if ext == ".mp4" {
			args = append(args, "-movflags", "+faststart")
		}
		if out, err := exec.Command("ffmpeg", append(args, file)...).CombinedOutput(); err != nil {
			t.Fatalf("make the film: %v\n%s", err, out)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		films[ext] = data
	}
	for _, tc := range []struct {
		name, ext string
		forceAAC  bool
		set       func(*HLSSession)
	}{
		{"copied", ".mkv", false, nil},
		{"copied", ".ts", false, nil},
		{"copied", ".mp4", false, nil},
		{"copied", ".avi", false, nil},
		{"from the middle", ".mkv", true, func(s *HLSSession) { s.StartOffset, s.TranscodingOffset = 35, 35 }},
		{"from the middle", ".mp4", false, func(s *HLSSession) { s.StartOffset, s.TranscodingOffset = 35, 35 }},
		{"cast", ".ts", true, func(s *HLSSession) { s.CastMode, s.PlaybackTarget, s.forceSoftwareEncode = true, "cast", true }},
		{"stable copy", ".mp4", false, func(s *HLSSession) {
			s.StableCopy = true
			for at := 0.0; at < 60; at += 3 {
				s.CopySegmentStarts = append(s.CopySegmentStarts, at)
			}
		}},
	} {
		t.Run(tc.name+tc.ext, func(t *testing.T) {
			t.Parallel()
			data := films[tc.ext]
			run := func(drops ...int) (map[string][]byte, *droppingFile) {
				source := &droppingFile{data: data, drops: drops}
				m := NewHLSManager(t.TempDir(), "ffmpeg", "ffprobe", source)
				defer m.Shutdown()
				session := pipeSession(t, m, 60)
				session.Path, session.OriginalPath = "/movies/film"+tc.ext, "/webdav/movies/film"+tc.ext
				if tc.set != nil {
					tc.set(session)
				}
				if err := m.startTranscoding(context.Background(), session, tc.forceAAC); err != nil {
					t.Fatalf("startTranscoding: %v", err)
				}
				if !session.Completed || session.RecoveryAttempts != 0 {
					t.Errorf("completed %v, %d recoveries", session.Completed, session.RecoveryAttempts)
				}
				made := map[string][]byte{}
				files, _ := filepath.Glob(filepath.Join(session.OutputDir, "*"))
				for _, file := range files {
					made[filepath.Base(file)], _ = os.ReadFile(file)
				}
				return made, source
			}
			want, _ := run()
			got, source := run(len(data)*7/10, len(data)*8/10, len(data)*9/10)
			if len(source.starts) != 4 || len(want) < 5 {
				t.Fatalf("opened at %v; %d files", source.starts, len(want))
			}
			for name, content := range want {
				if !bytes.Equal(got[name], content) {
					t.Errorf("%s differs: %d bytes, %d without the breaks", name, len(got[name]), len(content))
				}
			}
			if len(got) != len(want) {
				t.Errorf("%d files, %d without the breaks", len(got), len(want))
			}
		})
	}
}

// Once the source is gone, the session ends with what it has and is not started
// again.
func TestHLSOfASourceThatIsGoneE2E(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	for name, dropAt := range map[string]int{"at once": 0, "in the middle": 2} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "film.ts")
			if out, err := exec.Command("ffmpeg", "-y", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
				"-t", "30", "-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-c:a", "aac", file).CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			source := &droppingFile{data: data, refuse: 100}
			if source.drops = []int{0}; dropAt > 0 {
				source.drops = []int{len(data) / dropAt}
			}
			m := NewHLSManager(t.TempDir(), "ffmpeg", "ffprobe", source)
			defer m.Shutdown()
			session := pipeSession(t, m, 30)
			session.Path = "/movies/film.ts"
			err = m.startTranscoding(context.Background(), session, false)
			health, _ := m.SourceHealth(session.ID)
			if err == nil || !health.Completed || !health.RecoveryExhausted || len(source.starts) != 1 || session.RecoveryAttempts != 0 {
				t.Fatalf("%v, %+v, opened at %v, %d recoveries", err, health, source.starts, session.RecoveryAttempts)
			}
			if made := m.findHighestSegmentNumber(session); session.FinalSegmentCount != made || made >= 14 || dropAt > 0 && made < 4 {
				t.Errorf("last segment %d, announced %d", made, session.FinalSegmentCount)
			}
		})
	}
}
