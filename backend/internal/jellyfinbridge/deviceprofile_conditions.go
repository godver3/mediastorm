package jellyfinbridge

import (
	"slices"
	"strconv"
	"strings"
)

// unknownPasses makes the condition optional for lenient facts.
func (f streamFacts) unknownPasses(c profileCondition) profileCondition {
	if f.lenient {
		c.IsRequired = boolPtr(false)
	}
	return c
}

func (f streamFacts) videoCondition(c profileCondition) bool {
	c = f.unknownPasses(c)
	switch strings.ToLower(c.Property) {
	case "width":
		return intCondition(c, f.width)
	case "height":
		return intCondition(c, f.height)
	case "videobitdepth":
		return intCondition(c, f.bitDepth)
	case "videobitrate":
		return intCondition(c, f.videoBitrate)
	case "videoprofile":
		return stringCondition(c, f.videoProfile)
	case "videolevel":
		return floatCondition(c, f.videoLevel)
	case "videoframerate":
		return floatCondition(c, f.framerate)
	case "videorangetype":
		return rangeCondition(c, f.rangeType)
	case "isinterlaced":
		return boolCondition(c, f.interlaced)
	case "numaudiostreams":
		return intCondition(c, intPtr(f.numAudio))
	case "numvideostreams":
		if f.videoCodec == "" {
			return intCondition(c, nil)
		}
		return intCondition(c, intPtr(1))
	case "numstreams":
		return intCondition(c, intPtr(f.numStreams))
	case "refframes", "packetlength", "videorotation":
		return intCondition(c, nil)
	case "isanamorphic", "isavc":
		return boolCondition(c, nil)
	case "videocodectag", "videotimestamp":
		return stringCondition(c, "")
	}
	return true
}

func (f streamFacts) audioCondition(c profileCondition) bool {
	c = f.unknownPasses(c)
	switch strings.ToLower(c.Property) {
	case "audiochannels":
		return intCondition(c, f.audioChannels)
	case "audiobitrate":
		return intCondition(c, f.audioBitrate)
	case "audiosamplerate":
		return intCondition(c, f.audioSampleRate)
	case "audiobitdepth":
		return intCondition(c, nil)
	case "audioprofile":
		return stringCondition(c, f.audioProfile)
	case "issecondaryaudio":
		return boolCondition(c, f.secondaryAudio)
	}
	return true
}

func intCondition(c profileCondition, v *int) bool {
	if v == nil {
		return !c.required()
	}
	if strings.EqualFold(c.Condition, "EqualsAny") {
		for _, part := range strings.Split(c.Value, "|") {
			if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n == *v {
				return true
			}
		}
		return false
	}
	want, err := strconv.Atoi(strings.TrimSpace(c.Value))
	if err != nil {
		return false
	}
	return compareCondition(c.Condition, float64(*v), float64(want))
}

func floatCondition(c profileCondition, v *float64) bool {
	if v == nil {
		return !c.required()
	}
	if strings.EqualFold(c.Condition, "EqualsAny") {
		for _, part := range strings.Split(c.Value, "|") {
			if n, err := strconv.ParseFloat(strings.TrimSpace(part), 64); err == nil && n == *v {
				return true
			}
		}
		return false
	}
	want, err := strconv.ParseFloat(strings.TrimSpace(c.Value), 64)
	if err != nil {
		return false
	}
	return compareCondition(c.Condition, *v, want)
}

func compareCondition(condition string, v, want float64) bool {
	switch strings.ToLower(condition) {
	case "equals":
		return v == want
	case "notequals":
		return v != want
	case "lessthanequal":
		return v <= want
	case "greaterthanequal":
		return v >= want
	}
	return false
}

func stringCondition(c profileCondition, v string) bool {
	if v == "" {
		return !c.required()
	}
	switch strings.ToLower(c.Condition) {
	case "equalsany":
		for _, part := range strings.Split(c.Value, "|") {
			if strings.EqualFold(part, v) {
				return true
			}
		}
		return false
	case "equals":
		return strings.EqualFold(c.Value, v)
	case "notequals":
		return !strings.EqualFold(c.Value, v)
	}
	return false
}

func boolCondition(c profileCondition, v *bool) bool {
	if v == nil {
		return !c.required()
	}
	want, err := strconv.ParseBool(strings.TrimSpace(c.Value))
	if err != nil {
		return false
	}
	switch strings.ToLower(c.Condition) {
	case "equals":
		return *v == want
	case "notequals":
		return *v != want
	}
	return false
}

// videoRangeTypes are Jellyfin's VideoRangeType names. A condition value
// that is none of them fails, as on the server: Android TV sends NotEquals
// with a "|" list, which never parses, and scopes it with ApplyConditions to
// the range types it lists.
var videoRangeTypes = []string{
	"Unknown", "SDR", "HDR10", "HLG", "DOVI", "DOVIWithHDR10", "DOVIWithHLG", "DOVIWithSDR",
	"DOVIWithEL", "DOVIWithHDR10Plus", "DOVIWithELHDR10Plus", "DOVIInvalid", "HDR10Plus",
}

func rangeCondition(c profileCondition, v string) bool {
	if v == "" || strings.EqualFold(v, "Unknown") {
		return !c.required()
	}
	if strings.EqualFold(v, "HDR10Plus") && rangeCondition(c, "HDR10") {
		return true // HDR10+ plays as HDR10
	}
	known := func(s string) bool {
		return slices.ContainsFunc(videoRangeTypes, func(t string) bool { return strings.EqualFold(t, strings.TrimSpace(s)) })
	}
	switch strings.ToLower(c.Condition) {
	case "equalsany":
		for _, part := range strings.Split(c.Value, "|") {
			if known(part) && strings.EqualFold(strings.TrimSpace(part), v) {
				return true
			}
		}
		return false
	case "equals":
		return known(c.Value) && strings.EqualFold(strings.TrimSpace(c.Value), v)
	case "notequals":
		return known(c.Value) && !strings.EqualFold(strings.TrimSpace(c.Value), v)
	}
	return false
}

// containerFromFormat maps ffprobe's format name to a Jellyfin container.
func containerFromFormat(format string) string {
	names := strings.Split(strings.ToLower(format), ",")
	switch {
	case slices.Contains(names, "matroska"):
		return "mkv"
	case slices.Contains(names, "mp4"), slices.Contains(names, "mov"):
		return "mp4"
	case slices.Contains(names, "mpegts"):
		return "ts"
	case slices.Contains(names, "avi"):
		return "avi"
	case slices.Contains(names, "webm"):
		return "webm"
	}
	return ""
}
