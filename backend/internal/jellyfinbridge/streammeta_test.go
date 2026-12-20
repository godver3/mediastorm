package jellyfinbridge

import (
	"testing"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
)

func TestDescribeStreams(t *testing.T) {
	status := &playback.PrequeueStatusResponse{
		DisplayName: "Movie.2024.2160p.UHD.BluRay.HDR10+.TrueHD.Atmos.7.1-GRP.mkv", HasHDR10: true,
		AudioTracks: []playback.AudioTrackInfo{
			{Index: 1, Codec: "truehd", Language: "eng", Profile: "Dolby TrueHD + Dolby Atmos"},
			{Index: 2, Codec: "dts", Language: "ger", Profile: "DTS-HD MA + DTS:X", Title: "German DTS:X"},
			{Index: 3, Codec: "aac", Language: "xyz"},
		},
		SubtitleTracks: []playback.SubtitleTrackInfo{
			{Index: 0, AbsoluteIndex: 4, Language: "eng", Codec: "subrip"},
			{Index: 1, AbsoluteIndex: 5, Language: "fre", Codec: "hdmv_pgs_subtitle", IsBitmap: true, Forced: true},
			{Index: 2, AbsoluteIndex: 6, Codec: "ass", Title: "Signs"},
		},
	}
	probe := &mediaProbe{}
	probe.VideoStreams = append(probe.VideoStreams, struct {
		Index          int    `json:"index"`
		CodecName      string `json:"codecName"`
		Width          int    `json:"width"`
		Height         int    `json:"height"`
		BitRate        int64  `json:"bitRate"`
		PixFmt         string `json:"pixFmt"`
		Profile        string `json:"profile"`
		Level          int    `json:"level"`
		AvgFrameRate   string `json:"avgFrameRate"`
		ColorTransfer  string `json:"colorTransfer"`
		ColorPrimaries string `json:"colorPrimaries"`
		ColorSpace     string `json:"colorSpace"`
		HasDolbyVision bool   `json:"hasDolbyVision"`
		DVProfile      string `json:"dolbyVisionProfile"`
		Interlaced     bool   `json:"interlaced"`
	}{CodecName: "hevc", Width: 3840, Height: 2160, PixFmt: "yuv420p10le", ColorTransfer: "smpte2084"})
	for _, a := range []struct {
		idx         int
		layout      string
		channels    int
		disposition map[string]int
	}{{1, "7.1", 8, map[string]int{"default": 1}}, {2, "7.1", 8, nil}, {3, "stereo", 2, nil}} {
		probe.AudioStreams = append(probe.AudioStreams, struct {
			Index         int            `json:"index"`
			CodecName     string         `json:"codecName"`
			Channels      int            `json:"channels"`
			SampleRate    int            `json:"sampleRate"`
			BitRate       int64          `json:"bitRate"`
			ChannelLayout string         `json:"channelLayout"`
			Profile       string         `json:"profile"`
			Language      string         `json:"language"`
			Title         string         `json:"title"`
			Disposition   map[string]int `json:"disposition"`
		}{Index: a.idx, Channels: a.channels, ChannelLayout: a.layout, Disposition: a.disposition})
	}
	for _, s := range []struct {
		idx         int
		disposition map[string]int
	}{{4, map[string]int{"hearing_impaired": 1, "default": 1}}, {5, nil}, {6, nil}} {
		probe.SubtitleStreams = append(probe.SubtitleStreams, struct {
			Index       int            `json:"index"`
			CodecName   string         `json:"codecName"`
			Language    string         `json:"language"`
			Title       string         `json:"title"`
			Disposition map[string]int `json:"disposition"`
			IsBitmap    bool           `json:"isBitmap"`
		}{Index: s.idx, Disposition: s.disposition})
	}

	streams := mediaStreamsFromStatus(status)
	applyProbe(streams, probe)
	describeStreams(streams, status, probe)
	byIndex := map[string]dto.MediaStream{}
	for _, st := range streams {
		byIndex[st.Type+string(rune('0'+st.Index))] = st
	}

	if v := byIndex["Video0"]; v.VideoRangeType != "HDR10Plus" || v.DisplayTitle != "4K HEVC HDR10+" {
		t.Errorf("video = %q %q", v.VideoRangeType, v.DisplayTitle)
	}
	for key, want := range map[string]struct{ title, spatial string }{
		"Audio1": {"English - Dolby TrueHD + Dolby Atmos - 7.1 - Default", "DolbyAtmos"},
		"Audio2": {"German DTS:X - DTS-HD MA + DTS:X - 7.1", "DTSX"},
		"Audio3": {"XYZ - AAC - stereo", ""},
	} {
		if a := byIndex[key]; a.DisplayTitle != want.title || a.AudioSpatialFormat != want.spatial {
			t.Errorf("%s = %q %q, want %q %q", key, a.DisplayTitle, a.AudioSpatialFormat, want.title, want.spatial)
		}
	}
	for key, want := range map[string]struct {
		title string
		hi    bool
	}{
		"Subtitle4": {"English - Hearing Impaired - Default - SRT", true},
		"Subtitle5": {"French - Forced - PGSSUB", false},
		"Subtitle6": {"Signs - Und - ASS", false},
	} {
		if s := byIndex[key]; s.DisplayTitle != want.title || s.IsHearingImpaired != want.hi {
			t.Errorf("%s = %q hi=%v, want %q hi=%v", key, s.DisplayTitle, s.IsHearingImpaired, want.title, want.hi)
		}
	}

	// HDR10 without the release saying HDR10+ stays HDR10.
	status.DisplayName = "Movie.2024.2160p.UHD.BluRay.HDR.mkv"
	streams = mediaStreamsFromStatus(status)
	applyProbe(streams, probe)
	describeStreams(streams, status, probe)
	if streams[0].VideoRangeType != "HDR10" {
		t.Errorf("plain HDR10 = %q", streams[0].VideoRangeType)
	}
}

func TestLanguageName(t *testing.T) {
	for in, want := range map[string]string{"eng": "English", "ger": "German", "deu": "German", "de": "German", "pt-BR": "Portuguese", "und": "", "": "", "qaa": "QAA"} {
		if got := languageName(in); got != want {
			t.Errorf("languageName(%q) = %q, want %q", in, got, want)
		}
	}
}
