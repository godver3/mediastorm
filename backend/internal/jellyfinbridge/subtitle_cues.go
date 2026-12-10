package jellyfinbridge

import (
	"strconv"
	"strings"
)

// subtitleTrackInfo is Jellyfin's SubtitleTrackInfo, what Stream.js returns:
// jellyfin-web loads every text track (other than ASS/SSA) this way.
type subtitleTrackInfo struct {
	TrackEvents []subtitleTrackEvent `json:"TrackEvents"`
}

type subtitleTrackEvent struct {
	ID                 string `json:"Id"`
	Text               string `json:"Text"`
	StartPositionTicks int64  `json:"StartPositionTicks"`
	EndPositionTicks   int64  `json:"EndPositionTicks"`
}

// vttTrackEvents turns WebVTT cues into track events. Cue lines are joined
// with "\n" (jellyfin-web splits on it); cue settings, NOTE/STYLE/REGION
// blocks and cue identifiers are dropped. Inline tags stay: the client
// strips or renders them as it does for the server's own output.
func vttTrackEvents(vtt string) []subtitleTrackEvent {
	vtt = strings.ReplaceAll(strings.TrimPrefix(vtt, string(rune(0xFEFF))), "\r\n", "\n")
	events := []subtitleTrackEvent{}
	for _, block := range strings.Split(vtt, "\n\n") {
		lines := strings.Split(strings.Trim(block, "\n"), "\n")
		timing := -1
		for i, line := range lines {
			if strings.Contains(line, "-->") {
				timing = i
				break
			}
		}
		if timing < 0 {
			continue
		}
		parts := strings.SplitN(lines[timing], "-->", 2)
		start, ok1 := vttTicks(parts[0])
		end, ok2 := vttTicks(parts[1])
		text := strings.TrimSpace(strings.Join(lines[timing+1:], "\n"))
		if !ok1 || !ok2 || text == "" {
			continue
		}
		events = append(events, subtitleTrackEvent{
			ID: strconv.Itoa(len(events) + 1), Text: text,
			StartPositionTicks: start, EndPositionTicks: end,
		})
	}
	return events
}

// vttTicks parses a WebVTT timestamp ("01:02:03.456" or "02:03.456", cue
// settings after it ignored) into 100 ns ticks.
func vttTicks(s string) (int64, bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, false
	}
	clock, frac, _ := strings.Cut(strings.Replace(fields[0], ",", ".", 1), ".")
	units := strings.Split(clock, ":")
	if len(units) < 2 || len(units) > 3 {
		return 0, false
	}
	var seconds int64
	for _, u := range units {
		n, err := strconv.ParseInt(u, 10, 64)
		if err != nil || n < 0 {
			return 0, false
		}
		seconds = seconds*60 + n
	}
	var ms int64
	if frac != "" {
		frac = (frac + "000")[:3]
		n, err := strconv.ParseInt(frac, 10, 64)
		if err != nil {
			return 0, false
		}
		ms = n
	}
	return (seconds*1000 + ms) * 10_000, true
}
