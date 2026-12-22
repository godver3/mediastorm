package nzbfilesystem

import (
	"testing"
	"time"

	metapb "novastream/internal/nzb/metadata/proto"
)

func TestGapFillers(t *testing.T) {
	meta := func(article string, encryption metapb.Encryption) *metapb.FileMetadata {
		return &metapb.FileMetadata{FileSize: 1 << 30, Encryption: encryption, SegmentData: []*metapb.SegmentData{{Id: article}}}
	}
	var f gapFillers
	plain := meta("a", metapb.Encryption_NONE)
	for name, want := range map[string]bool{"/x.mkv": true, "/x.WEBM": true, "/x.ts": true, "/x.m2ts": true, "/x.mp4": false, "/x": false} {
		if got := f.get(name, plain) != nil; got != want {
			t.Errorf("%s filled = %v, want %v", name, got, want)
		}
	}
	for _, encryption := range []metapb.Encryption{metapb.Encryption_HEADERS, metapb.Encryption_RCLONE} {
		if f.get("/x.mkv", meta("a", encryption)) != nil {
			t.Errorf("file encrypted with %v is filled", encryption)
		}
	}

	first := f.get("/x.mkv", plain)
	if f.get("/x.mkv", plain) != first {
		t.Error("opening a file again starts counting afresh")
	}
	if f.get("/x.mkv", meta("b", metapb.Encryption_NONE)) == first {
		t.Error("another file under the same name shares the count")
	}
	f.byName["/x.ts"].openedAt = time.Now().Add(-gapFillerTTL - time.Minute)
	f.get("/x.mkv", plain)
	if _, ok := f.byName["/x.ts"]; ok {
		t.Error("a file not opened for long is still remembered")
	}
}
