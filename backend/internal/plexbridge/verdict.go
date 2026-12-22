package plexbridge

import (
	"slices"
	"strconv"
)

// verdict is how a version is delivered.
type verdict struct {
	direct     bool
	code       int
	text       string
	video      bool // copied, not encoded
	audio      bool
	burn       bool   // the chosen subtitle becomes part of the picture
	embed      string // the format of the chosen subtitle as a track of the segments
	width      int
	height     int
	videoCodec string
	audioCodec string
	shrunk     bool // the picture is made smaller
}

// What the segments of a conversion can carry as MPEG-TS, the form the core
// gives them unless an app takes MP4 and the picture is copied in another
// format than H.264.
var (
	tsVideo = []string{"h264", "hevc"}
	tsAudio = []string{"aac", "ac3", "eac3", "dca", "mp3", "mp2"}
)

// mp4 reports whether segments may be MP4.
func (t target) mp4() bool { return t.protocol == "dash" || slices.Contains(t.container, "mp4") }

// inTS returns the codecs of a target MPEG-TS carries.
func (t target) inTS() playable {
	carried := func(list, by []string) (out []string) {
		for _, c := range by {
			if allows(list, c) {
				out = append(out, c)
			}
		}
		return out
	}
	video := tsVideo
	if t.mp4() { // where MP4 is taken, only H.264 comes as MPEG-TS
		video = tsVideo[:1]
	}
	return playable{t.container, carried(t.video, video), carried(t.audio, tsAudio)}
}

// largest is the largest picture an encode may have, 0: any. It is H.264.
func (w wish) largest() (width, height int) {
	width, height = w.width, w.height
	lower := func(have *int, l limitation) {
		if n, err := strconv.Atoi(l.value); err == nil && n > 0 && (*have == 0 || n < *have) {
			*have = n
		}
	}
	for _, l := range w.profile.limits {
		if l.scope != "videoCodec" || l.kind != "upperBound" || l.scopeName != "h264" && l.scopeName != "*" {
			continue
		}
		switch l.name {
		case "video.width":
			lower(&width, l)
		case "video.height":
			lower(&height, l)
		}
	}
	return width, height
}

func (w wish) judge(f facts) verdict {
	v := verdict{code: 1000, text: "Direct play OK."}
	switch {
	case !w.direct:
		v.code, v.text = 3000, "App cannot direct play this item. Direct play is disabled."
	case w.maxBitrate > 0 && (f.bitrate > w.maxBitrate || !w.decided && f.rate() > w.maxBitrate):
		// Also for an app that has decided: it does not look at the quality
		// chosen last.
		v.code, v.text = 3001, "Not enough bandwidth for direct play of this item. Required bandwidth is "+text(f.rate())+"kbps and only "+text(w.maxBitrate)+"kbps is available."
	case w.decided:
	case !slices.ContainsFunc(w.profile.direct, func(p playable) bool {
		return allows(p.container, f.container) && allows(p.video, f.videoCodec()) && allows(p.audio, f.audioCodec())
	}):
		v.code, v.text = 3000, "App cannot direct play this item. No direct play video profile exists for protocol http, with container "+f.container+", and video codec "+f.videoCodec()+"."
	default:
		if why := w.profile.broken(f); why != "" {
			v.code, v.text = 3000, "This app cannot play this item. The reason is: "+why+"."
		}
	}
	if v.code == 1000 {
		v.direct = true
		return v
	}
	t := w.profile.target(w.protocol)
	v.videoCodec, v.audioCodec, v.burn = "h264", "aac", f.burn
	if f.video != nil {
		v.width, v.height = deref(f.video.Width), deref(f.video.Height)
		within := func(width, height int) bool {
			return (width == 0 || v.width <= width) && (height == 0 || v.height <= height)
		}
		taken := t.mp4() && allows(t.video, f.videoCodec()) || slices.Contains(t.inTS().video, f.videoCodec())
		v.video = w.copyVideo && !v.burn && within(w.width, w.height) && taken && (w.maxBitrate == 0 || f.rate() <= w.maxBitrate) && w.profile.broken(f, "videoCodec") == ""
		if v.video {
			v.videoCodec = f.videoCodec()
		} else if width, height := w.largest(); !within(width, height) && v.width > 0 && v.height > 0 {
			scale := 1.0
			if width > 0 {
				scale = min(scale, float64(width)/float64(v.width))
			}
			if height > 0 {
				scale = min(scale, float64(height)/float64(v.height))
			}
			v.width, v.height, v.shrunk = int(float64(v.width)*scale)&^1, int(float64(v.height)*scale)&^1, true
		}
	}
	if f.audio != nil {
		taken := slices.Contains(t.inTS().audio, f.audioCodec())
		if v.videoCodec != "h264" && t.mp4() {
			taken = allows(t.audio, f.audioCodec())
		}
		v.audio = w.copyAudio && taken && w.profile.broken(f, "videoAudioCodec", "audioCodec") == ""
		if v.audio {
			v.audioCodec = f.audioCodec()
		}
	}
	return v
}

// limit is the streaming limit for an encode in bit/s. The core picks the size
// of the picture by it, so one that has to shrink lowers the limit.
func (w wish) limit(v verdict) int64 {
	limit := w.maxBitrate * 1000
	if !v.shrunk {
		return limit
	}
	size := int64(0)
	switch {
	case v.width <= 854:
		size = 1_500_000
	case v.width <= 1280:
		size = 3_000_000
	case v.width <= 1920:
		size = 12_000_000
	case v.width <= 2560:
		size = 25_000_000
	default:
		return limit
	}
	if limit == 0 || size < limit {
		return size
	}
	return limit
}
