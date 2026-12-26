package handlers

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A session resuming mid-title numbers its first segment by its place in the
// title. That is no lead over a player that has not requested anything yet:
// throttling it starved FFmpeg before the first segment was finished.
func TestThrottledReaderCountsAheadFromTheSessionStart(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		start, requested, highest int
		throttled                 bool
	}{
		{"resume, nothing requested", 284, -1, 284, false},
		{"resume, player still at zero", 67, 0, 67, false},
		{"resume, far ahead of the start", 67, -1, 83, true},
		{"resume, player moved on", 67, 80, 90, false},
		{"from the beginning, far ahead", 0, -1, 16, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "segment"+strconv.Itoa(tc.highest)+".ts"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			reader := newThrottledReader(strings.NewReader("data"), &HLSSession{
				OutputDir: dir, SegmentStartNumber: tc.start, MaxSegmentRequested: tc.requested,
			})
			if n, err := reader.Read(make([]byte, 4)); n != 4 || err != nil {
				t.Fatalf("read: %d, %v", n, err)
			}
			if got := reader.throttleCount > 0; got != tc.throttled {
				t.Fatalf("throttled = %v, want %v", got, tc.throttled)
			}
		})
	}
}
