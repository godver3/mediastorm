package jellyfinbridge

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
)

// A client's DeviceProfile, evaluated the way Jellyfin's stream builder does:
// the DirectPlayProfiles name the containers and codecs, ContainerProfiles
// and CodecProfiles add conditions (profile, level, resolution, bit depth,
// range type, channels, ...). Android TV lists AV1, H.264 and HEVC as direct
// playable on every device and restricts them only through those conditions.

type profileCondition struct {
	Condition  string `json:"Condition"`
	Property   string `json:"Property"`
	Value      string `json:"Value"`
	IsRequired *bool  `json:"IsRequired"`
}

// required is Jellyfin's default: a condition without IsRequired fails on an
// unknown value.
func (c profileCondition) required() bool { return c.IsRequired == nil || *c.IsRequired }

type clientProfile struct {
	MaxStreamingBitrate json.RawMessage `json:"MaxStreamingBitrate"`
	DirectPlayProfiles  []struct {
		Container  string `json:"Container"`
		VideoCodec string `json:"VideoCodec"`
		AudioCodec string `json:"AudioCodec"`
		Type       string `json:"Type"`
	} `json:"DirectPlayProfiles"`
	TranscodingProfiles []struct {
		Container string `json:"Container"`
		Type      string `json:"Type"`
		Protocol  string `json:"Protocol"`
	} `json:"TranscodingProfiles"`
	ContainerProfiles []struct {
		Type       string             `json:"Type"`
		Container  string             `json:"Container"`
		Conditions []profileCondition `json:"Conditions"`
	} `json:"ContainerProfiles"`
	CodecProfiles []struct {
		Type            string             `json:"Type"`
		Codec           string             `json:"Codec"`
		Container       string             `json:"Container"`
		Conditions      []profileCondition `json:"Conditions"`
		ApplyConditions []profileCondition `json:"ApplyConditions"`
	} `json:"CodecProfiles"`
	SubtitleProfiles []struct {
		Format    string `json:"Format"`
		Method    string `json:"Method"`
		Container string `json:"Container"`
	} `json:"SubtitleProfiles"`
}

func parseClientProfile(raw json.RawMessage) *clientProfile {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var profile clientProfile
	if json.Unmarshal(raw, &profile) != nil {
		return nil
	}
	return &profile
}

// maxStreamingBitrate is the profile's MaxStreamingBitrate (0: none).
func (cp *clientProfile) maxStreamingBitrate() int64 {
	if cp == nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.Trim(strings.TrimSpace(string(cp.MaxStreamingBitrate)), `"`), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// transcodingContainer is the segment container of the profile's HLS
// transcoding profile for video ("ts" without one).
func (cp *clientProfile) transcodingContainer() string {
	if cp != nil {
		for _, tp := range cp.TranscodingProfiles {
			if (tp.Type == "" || strings.EqualFold(tp.Type, "Video")) && strings.EqualFold(tp.Protocol, "hls") && strings.TrimSpace(tp.Container) != "" {
				return strings.ToLower(strings.TrimSpace(tp.Container))
			}
		}
	}
	return "ts"
}

// subtitleMethod reports whether the profile delivers format with method
// (External, Embed, Hls, Encode). Profiles name SubRip "srt" or "subrip",
// PGS "pgssub" or "pgs", VobSub "dvdsub", "vobsub" or "sub".
func (cp *clientProfile) subtitleMethod(format, method, container string) bool {
	if cp == nil {
		return false
	}
	names := subtitleFormatNames(format)
	for _, sp := range cp.SubtitleProfiles {
		if !strings.EqualFold(strings.TrimSpace(sp.Method), method) || !slices.Contains(names, strings.ToLower(strings.TrimSpace(sp.Format))) {
			continue
		}
		if strings.TrimSpace(sp.Container) != "" && !profileListMatches(sp.Container, container) {
			continue
		}
		return true
	}
	return false
}

func subtitleFormatNames(codec string) []string {
	codec = strings.ToLower(strings.TrimSpace(codec))
	switch codec {
	case "subrip", "srt":
		return []string{"srt", "subrip"}
	case "webvtt", "vtt":
		return []string{"vtt", "webvtt"}
	case "hdmv_pgs_subtitle", "pgssub", "pgs":
		return []string{"pgssub", "pgs"}
	case "dvd_subtitle", "dvdsub", "vobsub":
		return []string{"dvdsub", "vobsub", "sub"}
	case "dvb_subtitle", "dvbsub":
		return []string{"dvbsub"}
	case "mov_text":
		return []string{"mov_text", "tx3g"}
	}
	return []string{codec}
}

// streamFacts are the properties of the stream a profile's conditions test.
// nil and "" are unknown (not probed).
type streamFacts struct {
	container     string
	videoCodec    string
	width, height *int
	bitDepth      *int
	videoBitrate  *int
	videoProfile  string
	videoLevel    *float64
	rangeType     string
	framerate     *float64
	interlaced    *bool
	numAudio      int
	numStreams    int

	audioCodec      string
	audioChannels   *int
	audioBitrate    *int
	audioSampleRate *int
	audioProfile    string
	secondaryAudio  *bool

	// lenient lets an unknown value pass every condition (copyReasons).
	lenient bool
}

// factsFromStreams reads the facts from the MediaStreams handed out (after
// applyProbe); audio is the track playback starts with.
func factsFromStreams(streams []dto.MediaStream, container string, audio int) streamFacts {
	f := streamFacts{container: strings.ToLower(container), numStreams: len(streams)}
	firstAudio := -1
	for _, st := range streams {
		if st.Type == "Audio" {
			f.numAudio++
			if firstAudio < 0 {
				firstAudio = st.Index
			}
		}
	}
	for _, st := range streams {
		switch st.Type {
		case "Video":
			if f.videoCodec != "" || st.Codec == "" {
				continue
			}
			f.videoCodec = strings.ToLower(st.Codec)
			f.width, f.height, f.bitDepth, f.videoBitrate = st.Width, st.Height, st.BitDepth, st.BitRate
			f.videoProfile, f.videoLevel, f.rangeType = st.Profile, st.Level, st.VideoRangeType
			f.framerate = st.RealFrameRate
			if st.Width != nil {
				// Probed: interlacing is known.
				f.interlaced = boolPtr(st.IsInterlaced)
			}
		case "Audio":
			if st.Index != audio && !(audio < 0 && st.Index == firstAudio) {
				continue
			}
			f.audioCodec = strings.ToLower(st.Codec)
			f.audioChannels, f.audioBitrate, f.audioSampleRate = st.Channels, st.BitRate, st.SampleRate
			f.audioProfile = st.Profile
			f.secondaryAudio = boolPtr(st.Index != firstAudio)
		}
	}
	if f.rangeType == "" {
		for _, st := range streams {
			if st.Type == "Video" {
				f.rangeType = st.VideoRangeType
				break
			}
		}
	}
	return f
}

// estimateVideoBitrate fills in an unknown video bitrate from the source's
// overall bitrate (total, 0: unknown) minus the audio tracks' known
// bitrates, as Jellyfin does for files without a per-stream bitrate.
func (f *streamFacts) estimateVideoBitrate(streams []dto.MediaStream, total int64) {
	if f.videoBitrate != nil || f.videoCodec == "" || total <= 0 {
		return
	}
	for _, st := range streams {
		if st.Type == "Audio" && st.BitRate != nil {
			total -= int64(*st.BitRate)
		}
	}
	if total > 0 && total <= math.MaxInt32 {
		f.videoBitrate = intPtr(int(total))
	}
}

// Transcode reasons (Jellyfin's TranscodeReason names) that rule out copying
// the video or the audio into HLS too, not just playing the file directly.
// The codec tag and a second audio track are no reason: HLS carries the
// video in its own container and only the selected audio track.
var (
	videoCopyReasons = []string{
		"VideoProfileNotSupported", "VideoLevelNotSupported", "VideoResolutionNotSupported",
		"VideoBitDepthNotSupported", "VideoBitrateNotSupported", "VideoFramerateNotSupported",
		"RefFramesNotSupported", "InterlacedVideoNotSupported", "AnamorphicVideoNotSupported",
		"ContainerBitrateExceedsLimit",
	}
	audioCopyReasons = []string{
		"AudioChannelsNotSupported", "AudioProfileNotSupported", "AudioBitrateNotSupported",
		"AudioSampleRateNotSupported", "AudioBitDepthNotSupported",
	}
)

// directPlayReasons lists why the profile cannot play the stream as it is
// (none: it can). An absent profile restricts nothing, and an unknown video
// codec (not probed) is not held against it: clients fall back to the HLS
// TranscodingUrl when decoding fails.
func (cp *clientProfile) directPlayReasons(f streamFacts) []string {
	if cp == nil {
		return nil
	}
	var reasons []string
	add := func(r string) {
		if r != "" && !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}
	if cp.DirectPlayProfiles != nil {
		var best []string
		found := false
		for _, dp := range cp.DirectPlayProfiles {
			if dp.Type != "" && !strings.EqualFold(dp.Type, "Video") {
				continue
			}
			var miss []string
			if !profileListMatches(dp.Container, f.container) {
				miss = append(miss, "ContainerNotSupported")
			}
			if f.videoCodec != "" && !profileListMatches(dp.VideoCodec, f.videoCodec) {
				miss = append(miss, "VideoCodecNotSupported")
			}
			if f.audioCodec != "" && !profileListMatches(dp.AudioCodec, f.audioCodec) {
				miss = append(miss, "AudioCodecNotSupported")
			}
			if !found || len(miss) < len(best) {
				best, found = miss, true
			}
		}
		if !found {
			best = []string{"ContainerNotSupported"}
		}
		for _, r := range best {
			add(r)
		}
	}
	for _, cprof := range cp.ContainerProfiles {
		if (cprof.Type != "" && !strings.EqualFold(cprof.Type, "Video")) || !profileListMatches(cprof.Container, f.container) {
			continue
		}
		for _, cond := range cprof.Conditions {
			if !f.videoCondition(cond) {
				add(conditionReason(cond.Property))
			}
		}
	}
	for _, r := range cp.codecReasons(f) {
		add(r)
	}
	return reasons
}

// copyReasons lists what rules out copying the video and the audio into the
// client's HLS stream: its codec profiles evaluated for the transcoding
// container, as Jellyfin decides stream copy. A property that is not known
// (not probed, or never: codec tag, reference frames, anamorphic) passes:
// it costs direct play, not the copy.
func (cp *clientProfile) copyReasons(f streamFacts) (video, audio []string) {
	if cp == nil {
		return nil, nil
	}
	f.lenient = true
	f.container = cp.transcodingContainer()
	f.secondaryAudio = boolPtr(false) // the stream carries the one track
	for _, r := range cp.codecReasons(f) {
		switch {
		case slices.Contains(videoCopyReasons, r):
			video = append(video, r)
		case slices.Contains(audioCopyReasons, r):
			audio = append(audio, r)
		}
	}
	return video, audio
}

// codecReasons evaluates the CodecProfiles (Video for the video codec,
// VideoAudio for the audio track) that apply to the stream.
func (cp *clientProfile) codecReasons(f streamFacts) []string {
	var reasons []string
	for _, cprof := range cp.CodecProfiles {
		var codec string
		var test func(profileCondition) bool
		switch {
		case strings.EqualFold(cprof.Type, "Video"):
			codec, test = f.videoCodec, f.videoCondition
		case strings.EqualFold(cprof.Type, "VideoAudio"):
			codec, test = f.audioCodec, f.audioCondition
		default:
			continue
		}
		if codec == "" || !profileListMatches(cprof.Codec, codec) {
			continue
		}
		if strings.TrimSpace(cprof.Container) != "" && !profileListMatches(cprof.Container, f.container) {
			continue
		}
		applies := true
		for _, cond := range cprof.ApplyConditions {
			if !test(cond) {
				applies = false
				break
			}
		}
		if !applies {
			continue
		}
		for _, cond := range cprof.Conditions {
			if !test(cond) {
				if r := conditionReason(cond.Property); r != "" && !slices.Contains(reasons, r) {
					reasons = append(reasons, r)
				}
			}
		}
	}
	return reasons
}

// profileListMatches tests a profile's comma-separated container or codec
// list: empty matches everything, a leading "-" excludes the listed ones.
// An unknown value matches only an empty list.
func profileListMatches(list, value string) bool {
	list = strings.TrimSpace(list)
	if list == "" {
		return true
	}
	if value == "" {
		return false
	}
	exclude := strings.HasPrefix(list, "-")
	listed := false
	for _, item := range strings.Split(strings.TrimPrefix(list, "-"), ",") {
		if strings.EqualFold(strings.TrimSpace(item), value) {
			listed = true
			break
		}
	}
	return listed != exclude
}

// conditionReason is the transcode reason for a failed condition; conditions
// without one do not block (as in Jellyfin).
func conditionReason(property string) string {
	switch strings.ToLower(property) {
	case "audiobitrate":
		return "AudioBitrateNotSupported"
	case "audiochannels":
		return "AudioChannelsNotSupported"
	case "audioprofile":
		return "AudioProfileNotSupported"
	case "audiosamplerate":
		return "AudioSampleRateNotSupported"
	case "audiobitdepth":
		return "AudioBitDepthNotSupported"
	case "issecondaryaudio":
		return "SecondaryAudioNotSupported"
	case "width", "height":
		return "VideoResolutionNotSupported"
	case "isanamorphic":
		return "AnamorphicVideoNotSupported"
	case "isinterlaced":
		return "InterlacedVideoNotSupported"
	case "numstreams":
		return "StreamCountExceedsLimit"
	case "refframes":
		return "RefFramesNotSupported"
	case "videobitdepth":
		return "VideoBitDepthNotSupported"
	case "videobitrate":
		return "VideoBitrateNotSupported"
	case "videocodectag":
		return "VideoCodecTagNotSupported"
	case "videoframerate":
		return "VideoFramerateNotSupported"
	case "videolevel":
		return "VideoLevelNotSupported"
	case "videoprofile":
		return "VideoProfileNotSupported"
	case "videorangetype":
		return "VideoRangeTypeNotSupported"
	}
	return ""
}
