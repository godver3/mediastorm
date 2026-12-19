package hlsrelay

import (
	"strconv"
	"strings"
	"time"
)

// LiveWindowSegments is how many of a live media playlist's newest segments the relay lists.
// FFmpeg starts near a live playlist's end (live_start_index counts from there) and only reads
// on from it, while a channel with a DVR window can list hours of segments: ARD lists 3600 per
// playlist, and a master's playlists (video, three audio renditions) together would exceed the
// relay's resource limit, failing the playlist that comes last. A live_start_index further back
// than this would start at the first listed segment instead.
const LiveWindowSegments = 128

// trimLivePlaylist drops all but the newest LiveWindowSegments segments of a live media
// playlist. The media and discontinuity sequences count the dropped segments, and the key, map
// and program date that applied to the first kept segment are repeated before it, so the kept
// segments keep their numbers, keys and times. An EVENT playlist, which may only grow, is no
// longer one once trimmed. Other playlists come back unchanged.
func trimLivePlaylist(lines []string) []string {
	segments := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "#EXT-X-ENDLIST", strings.HasPrefix(trimmed, "#EXT-X-STREAM-INF"),
			strings.HasPrefix(trimmed, "#EXT-X-BYTERANGE"), strings.HasPrefix(trimmed, "#EXT-X-PART"),
			strings.HasPrefix(trimmed, "#EXT-X-SKIP"):
			return lines // not live, a master, or offsets that depend on earlier segments
		case trimmed != "" && !strings.HasPrefix(trimmed, "#"):
			segments++
		}
	}
	drop := segments - LiveWindowSegments
	if drop <= 0 {
		return lines
	}
	sequence, discontinuitySequence := 0, 0
	var header, kept []string
	var keys []string // the last key line per KEYFORMAT
	initMap := ""
	var programTime time.Time
	var pending, duration float64 // seconds since programTime; the next segment's
	discontinuities, dropped := 0, 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if dropped == drop {
			kept = append(kept, line)
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:"):
			sequence, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:")))
		case strings.HasPrefix(trimmed, "#EXT-X-DISCONTINUITY-SEQUENCE:"):
			discontinuitySequence, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-DISCONTINUITY-SEQUENCE:")))
		case trimmed == "#EXT-X-DISCONTINUITY":
			discontinuities++
		case strings.HasPrefix(trimmed, "#EXT-X-KEY:"):
			keys = setKey(keys, line)
		case strings.HasPrefix(trimmed, "#EXT-X-MAP:"):
			initMap = line
		case strings.HasPrefix(trimmed, "#EXT-X-PROGRAM-DATE-TIME:"):
			if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-PROGRAM-DATE-TIME:"))); err == nil {
				programTime, pending = t, 0
			}
		case strings.HasPrefix(trimmed, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(trimmed, "#EXTINF:"), ",")
			duration, _ = strconv.ParseFloat(strings.TrimSpace(value), 64)
		case trimmed == "" || strings.HasPrefix(trimmed, "#") && !segmentTag(trimmed):
			if dropped == 0 {
				header = append(header, line) // playlist tags before the first segment
			}
		case !strings.HasPrefix(trimmed, "#"):
			pending += duration // a program date between EXTINF and URI still starts this segment
			duration = 0
			dropped++
		}
	}
	out := make([]string, 0, len(header)+len(kept)+5)
	for _, line := range header {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:") && !strings.HasPrefix(trimmed, "#EXT-X-DISCONTINUITY-SEQUENCE:") &&
			trimmed != "#EXT-X-PLAYLIST-TYPE:EVENT" {
			out = append(out, line)
		}
	}
	out = append(out, "#EXT-X-MEDIA-SEQUENCE:"+strconv.Itoa(sequence+drop))
	if discontinuitySequence+discontinuities > 0 {
		out = append(out, "#EXT-X-DISCONTINUITY-SEQUENCE:"+strconv.Itoa(discontinuitySequence+discontinuities))
	}
	out = append(out, keys...)
	if initMap != "" {
		out = append(out, initMap)
	}
	if !programTime.IsZero() && !keptStartsWithProgramTime(kept) {
		at := programTime.Add(time.Duration(pending * float64(time.Second)))
		out = append(out, "#EXT-X-PROGRAM-DATE-TIME:"+at.Format("2006-01-02T15:04:05.000Z07:00"))
	}
	return append(out, kept...)
}

// setKey records a key line as the one in force for its KEYFORMAT (keys of several formats
// apply side by side).
func setKey(keys []string, line string) []string {
	format := keyFormat(line)
	for i, k := range keys {
		if keyFormat(k) == format {
			keys[i] = line
			return keys
		}
	}
	return append(keys, line)
}

func keyFormat(line string) string {
	_, rest, ok := strings.Cut(line, "KEYFORMAT=\"")
	if !ok {
		return "identity"
	}
	format, _, _ := strings.Cut(rest, "\"")
	return format
}

// segmentTag reports whether a tag belongs to the segment after it rather than to the playlist.
func segmentTag(tag string) bool {
	for _, prefix := range []string{"#EXTINF:", "#EXT-X-DISCONTINUITY", "#EXT-X-KEY:", "#EXT-X-MAP:", "#EXT-X-PROGRAM-DATE-TIME:",
		"#EXT-X-DATERANGE:", "#EXT-X-CUE", "#EXT-X-GAP", "#EXT-X-BITRATE:", "#EXT-X-SCTE35", "#EXT-X-ASSET", "#EXT-X-PLACEMENT"} {
		if strings.HasPrefix(tag, prefix) {
			return true
		}
	}
	return false
}

// keptStartsWithProgramTime reports whether the first kept segment carries its own program date.
func keptStartsWithProgramTime(kept []string) bool {
	for _, line := range kept {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "#EXT-X-PROGRAM-DATE-TIME:"):
			return true
		case trimmed != "" && !strings.HasPrefix(trimmed, "#"):
			return false
		}
	}
	return false
}
