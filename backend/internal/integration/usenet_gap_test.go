package integration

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
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/database"
	"novastream/internal/nzb/metadata"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/nzbfilesystem"
	"novastream/internal/usenet"
	"novastream/internal/usenetpool"
	"novastream/services/streaming"
)

const gapArticleSize = 700_000

// gapPool serves a file in articles named by their index; the ones in errs fail.
type gapPool struct {
	usenetpool.Pool
	data []byte
	errs map[int]error
	// noFill turns off filling articles without data.
	noFill bool
	// drop, when set, says after how many bytes the connection is lost while an
	// article is fetched; negative for never.
	drop func(article int) int
}

func (p *gapPool) Body(_ context.Context, id string, w io.Writer, _ []string) (int64, error) {
	i, err := strconv.Atoi(id)
	if err != nil {
		return 0, err
	}
	if err := p.errs[i]; err != nil {
		return 0, err
	}
	data := p.data[i*gapArticleSize : min((i+1)*gapArticleSize, len(p.data))]
	if p.drop != nil {
		if after := p.drop(i); after >= 0 {
			n := 0
			if after > 0 {
				n, _ = w.Write(data[:after])
			}
			return int64(n), fmt.Errorf("usenetpool: no provider available for %s: %w", id, io.EOF)
		}
	}
	n, err := w.Write(data)
	return int64(n), err
}

func (p *gapPool) GetMetricsSnapshot() usenetpool.PoolMetricsSnapshot {
	return usenetpool.PoolMetricsSnapshot{}
}

func (p *gapPool) GetPool() (usenetpool.Pool, error)              { return p, nil }
func (p *gapPool) SetProviders([]usenetpool.ProviderConfig) error { return nil }
func (p *gapPool) ClearPool() error                               { return nil }
func (p *gapPool) HasPool() bool                                  { return true }
func (p *gapPool) AvailableConnections() int                      { return 4 }

// tempDir is t.TempDir for what the filesystem writes to. It notes a damaged file
// in the background, which may still go on when the test has ended.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mediastorm-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for deadline := time.Now().Add(10 * time.Second); os.RemoveAll(dir) != nil && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
	})
	return dir
}

// gapSystem serves the pool's data as one file.
func gapSystem(t *testing.T, name string, pool *gapPool) *NzbSystem {
	t.Helper()
	service := metadata.NewMetadataService(tempDir(t))
	var segments []*metapb.SegmentData
	for off := 0; off < len(pool.data); off += gapArticleSize {
		size := int64(min(gapArticleSize, len(pool.data)-off))
		segments = append(segments, &metapb.SegmentData{Id: strconv.Itoa(off / gapArticleSize), EndOffset: size - 1, SegmentSize: size})
	}
	meta := service.CreateFileMetadata(int64(len(pool.data)), "source.nzb", metapb.FileStatus_FILE_STATUS_HEALTHY, segments, metapb.Encryption_NONE, "", "")
	if err := service.WriteFileMetadata(name, meta); err != nil {
		t.Fatal(err)
	}
	db, err := database.NewDB(database.Config{DatabasePath: filepath.Join(tempDir(t), "queue.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fill := !pool.noFill
	remote := nzbfilesystem.NewMetadataRemoteFile(service, database.NewHealthRepository(db.Connection()), pool, func() *config.AltMountConfig {
		return &config.AltMountConfig{Streaming: config.StreamingConfig{UsenetPool: config.UsenetPoolSettings{FillMissingArticles: &fill}}}
	})
	fs := nzbfilesystem.NewNzbFilesystem(remote).(*nzbfilesystem.NzbFilesystem)
	return &NzbSystem{fs: fs, nzbFs: fs}
}

func readStream(t *testing.T, system *NzbSystem, name, rangeHeader string) ([]byte, error) {
	t.Helper()
	response, err := system.Stream(context.Background(), streaming.Request{Path: "/webdav/" + name, Method: http.MethodGet, RangeHeader: rangeHeader})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Close()
	return io.ReadAll(response.Body)
}

var errEmptyArticle = fmt.Errorf("%w: %w", usenetpool.ErrArticleNotFoundInProviders, usenetpool.ErrArticleEmpty)

// A stream across an empty article has the length it announced and the bytes
// after the hole in their place, over the end of a reader's range too.
func TestStreamKeepsBytesInPlaceAcrossAnEmptyArticle(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 40*gapArticleSize/16)
	pool := &gapPool{data: data, errs: map[int]error{25: errEmptyArticle}}
	system := gapSystem(t, "movie.mkv", pool)

	want := bytes.Clone(data)
	hole := want[25*gapArticleSize : 26*gapArticleSize]
	copy(hole, bytes.Repeat([]byte{1}, len(hole)))
	for _, start := range []int{0, 25*gapArticleSize + 10} {
		got, err := readStream(t, system, "movie.mkv", fmt.Sprintf("bytes=%d-", start))
		if err != nil || !bytes.Equal(got, want[start:]) {
			t.Fatalf("from %d: read %d bytes, %v; want %d with the hole filled", start, len(got), err, len(want)-start)
		}
	}

	// Another file system: this one still holds articles 26 and 27.
	system = gapSystem(t, "movie.mkv", &gapPool{data: data, errs: map[int]error{25: errEmptyArticle, 26: errEmptyArticle, 27: errEmptyArticle}})
	got, err := readStream(t, system, "movie.mkv", "")
	var missing *usenet.ArticleNotFoundError
	if !errors.As(err, &missing) || len(got) != 27*gapArticleSize {
		t.Fatalf("three empty articles in a row: read %d bytes, %v; want it to end at the third", len(got), err)
	}
	// The player tries again from there: the limit still holds.
	if got, err := readStream(t, system, "movie.mkv", fmt.Sprintf("bytes=%d-", 27*gapArticleSize)); !errors.As(err, &missing) || len(got) != 0 {
		t.Fatalf("retry behind the limit: read %d bytes, %v; want none", len(got), err)
	}
}

// Players that ask for small ranges meet the limits as well: every request opens
// the file again.
func TestGapLimitsHoldAcrossRequests(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 40*gapArticleSize/16)
	pool := &gapPool{data: data, errs: map[int]error{}}
	for i := 10; i < 40; i++ {
		pool.errs[i] = errEmptyArticle
	}
	system := gapSystem(t, "movie.mkv", pool)
	const step = 512 << 10
	for start := 10 * gapArticleSize; ; start += step {
		_, err := readStream(t, system, "movie.mkv", fmt.Sprintf("bytes=%d-%d", start, start+step-1))
		if err != nil {
			var missing *usenet.ArticleNotFoundError
			if !errors.As(err, &missing) {
				t.Fatal(err)
			}
			return
		}
		if start+step > 12*gapArticleSize {
			t.Fatalf("still served filler at %d, past the second empty article in a row", start+step)
		}
	}
}

// In an MP4 the hole ends the stream, so that playback can move to another release.
func TestEmptyArticleEndsAnMP4Stream(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 40*gapArticleSize/16)
	system := gapSystem(t, "movie.mp4", &gapPool{data: data, errs: map[int]error{20: errEmptyArticle}})
	got, err := readStream(t, system, "movie.mp4", "")
	var missing *usenet.ArticleNotFoundError
	if !errors.As(err, &missing) || len(got) != 20*gapArticleSize {
		t.Fatalf("read %d bytes, %v; want it to end at the empty article", len(got), err)
	}
}

// Which holes are played past, and that the playback side hears of it once.
func TestStreamFillsMissingArticles(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 40*gapArticleSize/16)
	var filled []string
	nzbfilesystem.SetGapHook(func(name string) { filled = append(filled, name) })
	t.Cleanup(func() { nzbfilesystem.SetGapHook(nil) })
	missingArticle := usenetpool.ErrArticleNotFoundInProviders

	for _, tt := range []struct {
		name, file string
		errs       map[int]error
		noFill     bool
		end        int // article the stream ends at; 0 for the whole file
		told       bool
	}{
		{"mkv", "movies/a.mkv", map[int]error{20: missingArticle, 30: errEmptyArticle}, false, 0, true},
		{"ts, any case", "movies/b.M2TS", map[int]error{20: missingArticle}, false, 0, true},
		{"mp4", "movies/c.mp4", map[int]error{20: missingArticle}, false, 20, false},
		{"switched off, missing", "movies/d.mkv", map[int]error{20: missingArticle}, true, 20, false},
		{"switched off, empty", "movies/e.mkv", map[int]error{20: errEmptyArticle}, true, 20, false},
		{"at the start", "movies/f.mkv", map[int]error{1: missingArticle}, false, 1, false},
		{"three in a row", "movies/g.mkv", map[int]error{20: missingArticle, 21: errEmptyArticle, 22: missingArticle}, false, 22, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			filled = nil
			want := bytes.Clone(data)
			for i := range tt.errs {
				copy(want[i*gapArticleSize:], bytes.Repeat([]byte{1}, gapArticleSize))
			}
			if tt.end > 0 {
				want = want[:tt.end*gapArticleSize]
			}
			system := gapSystem(t, tt.file, &gapPool{data: data, errs: tt.errs, noFill: tt.noFill})
			requests := 1
			if tt.end == 0 {
				requests = 2 // the second one finds the gaps already known
			}
			for range requests {
				got, err := readStream(t, system, tt.file, "")
				var missing *usenet.ArticleNotFoundError
				if !bytes.Equal(got, want) || errors.As(err, &missing) != (tt.end > 0) || (tt.end == 0 && err != nil) {
					t.Fatalf("read %d bytes, %v; want %d", len(got), err, len(want))
				}
			}
			if (len(filled) == 1) != tt.told || len(filled) > 1 || (tt.told && filled[0] != "/"+tt.file) {
				t.Fatalf("told about %v, want told = %v", filled, tt.told)
			}
		})
	}
}

// FFmpeg gets past a filled hole in a Matroska file and copies the rest.
func TestFFmpegPlaysPastAFilledHoleEndToEnd(t *testing.T) {
	if os.Getenv("MEDIASTORM_FFMPEG_E2E") != "1" {
		t.Skip("set MEDIASTORM_FFMPEG_E2E=1 to run against ffmpeg")
	}
	src := filepath.Join(t.TempDir(), "src.mkv")
	gen := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24,noise=alls=40:allf=t",
		"-t", "20", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "8M", "-g", "24", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate: %v %s", err, out)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	hole := len(data) / gapArticleSize / 2
	if hole < 3 {
		t.Fatalf("test file too small: %d bytes", len(data))
	}
	system := gapSystem(t, "movie.mkv", &gapPool{data: data, errs: map[int]error{hole: usenetpool.ErrArticleNotFoundInProviders}})
	response, err := system.Stream(context.Background(), streaming.Request{Path: "/webdav/movie.mkv", Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Close()

	out := filepath.Join(t.TempDir(), "out.ts")
	copyTS := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-i", "pipe:0", "-c", "copy", "-f", "mpegts", out)
	copyTS.Stdin = response.Body
	if msg, err := copyTS.CombinedOutput(); err != nil {
		t.Fatalf("copy: %v %s", err, msg)
	}
	probe, err := exec.Command("ffprobe", "-loglevel", "error", "-select_streams", "v", "-show_entries", "packet=pts_time", "-of", "csv=p=0", out).Output()
	if err != nil {
		t.Fatal(err)
	}
	var pts []float64
	for _, line := range strings.Fields(string(probe)) {
		if v, err := strconv.ParseFloat(strings.TrimRight(line, ","), 64); err == nil {
			pts = append(pts, v)
		}
	}
	sort.Float64s(pts)
	if len(pts) < 2 {
		t.Fatalf("no video packets in the copy: %s", probe)
	}
	largest := 0.0
	for i := 1; i < len(pts); i++ {
		largest = max(largest, pts[i]-pts[i-1])
	}
	if length := pts[len(pts)-1] - pts[0]; length < 19 || largest > 5 {
		t.Fatalf("copy covers %.1f s with a gap of %.1f s; want all 20 s with only the hole missing", length, largest)
	}
}
