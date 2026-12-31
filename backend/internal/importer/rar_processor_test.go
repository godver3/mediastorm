package importer

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/javi11/rarlist"
	"github.com/stretchr/testify/require"
	metapb "novastream/internal/nzb/metadata/proto"
)

// helper to build segment of size with implicit 0-based offsets
func seg(id string, size int64) *metapb.SegmentData {
	return &metapb.SegmentData{Id: id, StartOffset: 0, EndOffset: size - 1, SegmentSize: size}
}

func TestArchivePasswordUsesNZBMetadata(t *testing.T) {
	files := []ParsedFile{{Filename: "movie.part1.rar"}, {Filename: "movie.part2.rar", Password: " archive-secret "}}
	require.Equal(t, "archive-secret", archivePassword(files))
}

// TestAnalyzeRarCancelledBeforeIndexingAbortsPromptly guards the OPP-6
// regression: a candidate cancelled after the winner was adopted must abort its
// RAR indexing with the context error (so the race classifies it "superseded")
// instead of indexing every volume to completion in the background. The reads
// check ctx per call, so an already-cancelled analysis must return promptly
// without touching the NNTP pool.
func TestAnalyzeRarCancelledBeforeIndexingAbortsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	files := []ParsedFile{
		{Filename: "Movie.part01.rar", IsRarArchive: true, Size: 1_000_000,
			Segments: []*metapb.SegmentData{seg("m1", 500_000), seg("m2", 500_000)}},
		{Filename: "Movie.part02.rar", IsRarArchive: true, Size: 1_000_000,
			Segments: []*metapb.SegmentData{seg("m3", 500_000), seg("m4", 500_000)}},
	}

	pool := &trackPool{}
	rh := NewRarProcessor(&trackManager{pool: pool, available: 0}, 4, 8)

	start := time.Now()
	_, err := rh.AnalyzeRarContentFromNzbProgressive(ctx, files, func(rarContent) bool { return true })
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
	// The abort must not spend time on network fetches: reads fail at the ctx
	// check, so the whole call should return in milliseconds.
	if elapsed > time.Second {
		t.Fatalf("cancelled RAR analysis took %v, want prompt abort", elapsed)
	}
	if pool.inFlight != 0 {
		t.Fatalf("cancelled RAR analysis touched the NNTP pool (inFlight=%d)", pool.inFlight)
	}
}

func TestEncryptedRarMetadataStoresDerivedCredentials(t *testing.T) {
	rp := &rarProcessor{}
	content := rarContent{
		Size:     1234,
		Segments: []*metapb.SegmentData{seg("article", 16)},
		AesKey:   []byte("0123456789abcdef0123456789abcdef"),
		AesIV:    []byte("0123456789abcdef"),
	}
	meta := rp.CreateFileMetadataFromRarContent(content, "movie.nzb")
	require.Equal(t, metapb.Encryption_HEADERS, meta.Encryption)
	require.Equal(t, base64.StdEncoding.EncodeToString(content.AesKey), meta.Password)
	require.Equal(t, base64.StdEncoding.EncodeToString(content.AesIV), meta.Salt)
	require.NotEqual(t, "archive-secret", meta.Password)
}

func TestSlicePartSegmentsBasic(t *testing.T) {
	segments := []*metapb.SegmentData{seg("a", 10), seg("b", 10), seg("c", 5)} // total 25

	// slice starting at 5 length 10 (covers second half of a and first half of b)
	out, covered, err := slicePartSegments(segments, 5, 10)
	require.NoError(t, err)
	require.Equal(t, int64(10), covered)
	require.Len(t, out, 2)
	require.Equal(t, int64(5), out[0].StartOffset)
	require.Equal(t, int64(9), out[0].EndOffset)
	require.Equal(t, "a", out[0].Id)
	require.Equal(t, int64(0), out[1].StartOffset)
	require.Equal(t, int64(4), out[1].EndOffset)
	require.Equal(t, "b", out[1].Id)
}

// A volume inside another archive starts and ends in the middle of articles.
func TestSlicePartSegmentsOfNestedVolume(t *testing.T) {
	segments := []*metapb.SegmentData{
		{Id: "a", StartOffset: 6, EndOffset: 9, SegmentSize: 10}, // bytes 0-3
		{Id: "b", StartOffset: 0, EndOffset: 7, SegmentSize: 10}, // bytes 4-11
		{Id: "c", StartOffset: 3, EndOffset: 9, SegmentSize: 10}, // bytes 12-18
		{Id: "d", StartOffset: 0, EndOffset: 9, SegmentSize: 10}, // bytes 19-28
	}

	out, covered, err := slicePartSegments(segments, 2, 13)
	require.NoError(t, err)
	require.Equal(t, int64(13), covered)
	require.Len(t, out, 3)
	for i, want := range []struct {
		id         string
		start, end int64
	}{{"a", 8, 9}, {"b", 0, 7}, {"c", 3, 5}} {
		require.Equal(t, want.id, out[i].Id)
		require.Equal(t, want.start, out[i].StartOffset)
		require.Equal(t, want.end, out[i].EndOffset)
	}
}

// The range reader must not run into the rest of an article behind the volume.
func TestSegmentLoadersStopAtTheEndOfNestedVolume(t *testing.T) {
	segments := []*metapb.SegmentData{
		{Id: "a", StartOffset: 6, EndOffset: 9, SegmentSize: 10},
		{Id: "b", StartOffset: 0, EndOffset: 0, SegmentSize: 10},
		{Id: "c", StartOffset: 3, EndOffset: 7, SegmentSize: 10},
	}
	for i, want := range []int64{10, 1, 8} {
		first, _, ok := dbSegmentLoader{segs: segments}.GetSegment(i)
		require.True(t, ok)
		second, _, ok := parallelDbSegmentLoader{segs: segments}.GetSegment(i)
		require.True(t, ok)
		require.Equal(t, first, second)
		require.Equal(t, segments[i].StartOffset, first.Start)
		require.Equal(t, want, first.Size)
	}
}

func TestSlicePartSegmentsExactSegment(t *testing.T) {
	segments := []*metapb.SegmentData{seg("a", 10), seg("b", 10)}
	out, covered, err := slicePartSegments(segments, 10, 10)
	require.NoError(t, err)
	require.Equal(t, int64(10), covered)
	require.Len(t, out, 1)
	require.Equal(t, "b", out[0].Id)
	require.Equal(t, int64(0), out[0].StartOffset)
	require.Equal(t, int64(9), out[0].EndOffset)
}

func TestSlicePartSegmentsBeyondEnd(t *testing.T) {
	segments := []*metapb.SegmentData{seg("a", 5)}
	out, covered, err := slicePartSegments(segments, 3, 10) // only 2 bytes available
	require.NoError(t, err)
	require.Equal(t, int64(2), covered)
	require.Len(t, out, 1)
	require.Equal(t, int64(3), out[0].StartOffset)
	require.Equal(t, int64(4), out[0].EndOffset)
}

func TestConvertAggregatedFilesToRarContentSinglePart(t *testing.T) {
	rp := &rarProcessor{}
	rarFiles := []ParsedFile{{Filename: "vol1.rar", Segments: []*metapb.SegmentData{seg("s1", 100)}}}
	ag := []rarlist.AggregatedFile{{Name: "file.bin", TotalPackedSize: 60, Parts: []rarlist.AggregatedFilePart{{Path: "vol1.rar", DataOffset: 10, PackedSize: 60}}}}

	out, err := rp.convertAggregatedFilesToRarContent(ag, rarFiles)
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Segments, 1)
	s := out[0].Segments[0]
	require.Equal(t, int64(10), s.StartOffset)
	require.Equal(t, int64(69), s.EndOffset)
}

func TestConvertAggregatedFilesToRarContentMultiPart(t *testing.T) {
	rp := &rarProcessor{}
	rarFiles := []ParsedFile{
		{Filename: "part1.rar", Segments: []*metapb.SegmentData{seg("p1s1", 50), seg("p1s2", 50)}}, // 100 bytes
		{Filename: "part2.rar", Segments: []*metapb.SegmentData{seg("p2s1", 30), seg("p2s2", 30)}}, // 60 bytes
	}
	ag := []rarlist.AggregatedFile{{
		Name:            "movie.mkv",
		TotalPackedSize: 120,
		Parts: []rarlist.AggregatedFilePart{
			{Path: "part1.rar", DataOffset: 20, PackedSize: 80}, // last 30 of first seg + all second seg (50) => 30+50=80
			{Path: "part2.rar", DataOffset: 0, PackedSize: 40},  // all first seg (30) + 10 of second seg
		},
	}}

	out, err := rp.convertAggregatedFilesToRarContent(ag, rarFiles)
	require.NoError(t, err)
	require.Len(t, out, 1)
	got := out[0]
	// Expect 4 segments: tail of p1s1, full p1s2, full p2s1, head of p2s2
	require.Len(t, got.Segments, 4)
	// tail of p1s1
	require.Equal(t, "p1s1", got.Segments[0].Id)
	require.Equal(t, int64(20), got.Segments[0].StartOffset)
	require.Equal(t, int64(49), got.Segments[0].EndOffset)
	// full p1s2
	require.Equal(t, "p1s2", got.Segments[1].Id)
	require.Equal(t, int64(0), got.Segments[1].StartOffset)
	require.Equal(t, int64(49), got.Segments[1].EndOffset)
	// full p2s1
	require.Equal(t, "p2s1", got.Segments[2].Id)
	require.Equal(t, int64(0), got.Segments[2].StartOffset)
	require.Equal(t, int64(29), got.Segments[2].EndOffset)
	// head p2s2
	require.Equal(t, "p2s2", got.Segments[3].Id)
	require.Equal(t, int64(0), got.Segments[3].StartOffset)
	require.Equal(t, int64(9), got.Segments[3].EndOffset)
}
