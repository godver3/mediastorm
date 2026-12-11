package jellyfinbridge

import (
	"strings"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
	"novastream/utils/language"
)

// describeStreams completes the MediaStreams the way Jellyfin describes
// them: container dispositions (hearing impaired, default), the spatial
// audio format, HDR10+ and display titles that name the language
// ("English - Dolby TrueHD + Dolby Atmos - 7.1 - Default").
func describeStreams(streams []dto.MediaStream, status *playback.PrequeueStatusResponse, m *mediaProbe) {
	for i := range streams {
		st := &streams[i]
		switch st.Type {
		case "Video":
			if st.VideoRangeType == "HDR10" && hdr10PlusRelease(status) {
				// ffprobe's stream summary cannot tell HDR10+ (its metadata
				// is per frame); the release name does, and HDR10+ plays as
				// HDR10 where it is not supported.
				st.VideoRangeType = "HDR10Plus"
				if strings.HasSuffix(st.DisplayTitle, "HDR10") {
					st.DisplayTitle += "+"
				}
			}
		case "Audio":
			var disposition map[string]int
			layout := ""
			if m != nil {
				for _, a := range m.AudioStreams {
					if a.Index == st.Index {
						disposition = a.Disposition
						layout = displayChannelLayout(a.ChannelLayout, a.Channels)
						if st.Profile == "" {
							st.Profile = a.Profile
						}
					}
				}
			}
			st.AudioSpatialFormat = audioSpatialFormat(st.Profile)
			attrs := []string{languageName(st.Language), audioFormatName(st.Codec, st.Profile), layout}
			if disposition["default"] > 0 {
				attrs = append(attrs, "Default")
			}
			st.DisplayTitle = streamTitle(st.Title, attrs)
		case "Subtitle":
			var disposition map[string]int
			if m != nil {
				for _, sub := range m.SubtitleStreams {
					if sub.Index == st.Index {
						disposition = sub.Disposition
					}
				}
			}
			st.IsHearingImpaired = disposition["hearing_impaired"] > 0
			st.IsForced = st.IsForced || disposition["forced"] > 0
			lang := languageName(st.Language)
			if lang == "" {
				lang = "Und"
			}
			attrs := []string{lang}
			if st.IsHearingImpaired {
				attrs = append(attrs, "Hearing Impaired")
			}
			if disposition["default"] > 0 {
				attrs = append(attrs, "Default")
			}
			if st.IsForced {
				attrs = append(attrs, "Forced")
			}
			attrs = append(attrs, subtitleFormatName(st.Codec))
			st.DisplayTitle = streamTitle(st.Title, attrs)
		}
	}
}

// streamTitle joins the attributes with " - "; a track title leads, and
// attributes it already names are left out.
func streamTitle(title string, attrs []string) string {
	out := []string{}
	if title = strings.TrimSpace(title); title != "" {
		out = append(out, title)
	}
	for _, a := range attrs {
		if a == "" || (title != "" && strings.Contains(strings.ToLower(title), strings.ToLower(a))) {
			continue
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return "Unknown"
	}
	return strings.Join(out, " - ")
}

// hdr10PlusRelease reports whether the release name says HDR10+.
func hdr10PlusRelease(status *playback.PrequeueStatusResponse) bool {
	if status == nil {
		return false
	}
	name := strings.ToLower(status.DisplayName + " " + status.StreamPath)
	for _, marker := range []string{"hdr10+", "hdr10plus", "hdr10.plus", "hdr10 plus"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// audioSpatialFormat is Jellyfin's AudioSpatialFormat from the codec
// profile ffprobe reports ("" for none).
func audioSpatialFormat(profile string) string {
	p := strings.ToLower(profile)
	switch {
	case strings.Contains(p, "atmos"):
		return "DolbyAtmos"
	case strings.Contains(p, "dts:x"), strings.Contains(p, "dts-x"):
		return "DTSX"
	}
	return ""
}

// audioFormatName is the codec as shown: ffprobe's profile when it says
// more than the codec ("Dolby TrueHD + Dolby Atmos", "DTS-HD MA"), else the
// codec.
func audioFormatName(codec, profile string) string {
	if p := strings.TrimSpace(profile); p != "" && !strings.EqualFold(p, "lc") {
		return p
	}
	return strings.ToUpper(codec)
}

func subtitleFormatName(codec string) string {
	switch strings.ToLower(codec) {
	case "subrip":
		return "SRT"
	case "hdmv_pgs_subtitle":
		return "PGSSUB"
	case "dvd_subtitle":
		return "DVDSUB"
	case "dvb_subtitle":
		return "DVBSUB"
	}
	return strings.ToUpper(codec)
}

// languageName is the English name of an ISO 639 code; an unknown code is
// shown as it is, upper case ("" for none or undetermined).
func languageName(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" || code == "und" {
		return ""
	}
	if name, ok := languageNames[code]; ok {
		return name
	}
	if name, ok := languageNames[language.NormalizeToCode(code)]; ok {
		return name
	}
	return strings.ToUpper(code)
}

// languageNames holds the ISO 639-2 (B and T) codes of the languages
// releases commonly carry.
var languageNames = map[string]string{
	"eng": "English", "deu": "German", "ger": "German", "fra": "French", "fre": "French",
	"spa": "Spanish", "ita": "Italian", "por": "Portuguese", "rus": "Russian",
	"jpn": "Japanese", "zho": "Chinese", "chi": "Chinese", "kor": "Korean",
	"nld": "Dutch", "dut": "Dutch", "pol": "Polish", "swe": "Swedish",
	"ces": "Czech", "cze": "Czech", "slk": "Slovak", "slo": "Slovak",
	"hun": "Hungarian", "tur": "Turkish", "ara": "Arabic", "hin": "Hindi",
	"tha": "Thai", "vie": "Vietnamese", "ind": "Indonesian", "msa": "Malay", "may": "Malay",
	"dan": "Danish", "nor": "Norwegian", "nob": "Norwegian Bokmål", "nno": "Norwegian Nynorsk",
	"fin": "Finnish", "ell": "Greek", "gre": "Greek", "heb": "Hebrew",
	"ukr": "Ukrainian", "ron": "Romanian", "rum": "Romanian", "bul": "Bulgarian",
	"hrv": "Croatian", "slv": "Slovenian", "srp": "Serbian", "bos": "Bosnian",
	"mkd": "Macedonian", "mac": "Macedonian", "sqi": "Albanian", "alb": "Albanian",
	"lit": "Lithuanian", "lav": "Latvian", "est": "Estonian", "isl": "Icelandic", "ice": "Icelandic",
	"fas": "Persian", "per": "Persian", "cat": "Catalan", "glg": "Galician",
	"eus": "Basque", "baq": "Basque", "fil": "Filipino", "tgl": "Tagalog",
	"tam": "Tamil", "tel": "Telugu", "ben": "Bengali", "urd": "Urdu",
	"mal": "Malayalam", "kan": "Kannada", "mar": "Marathi", "pan": "Punjabi",
	"lat": "Latin", "gle": "Irish", "cym": "Welsh", "wel": "Welsh",
	"afr": "Afrikaans", "swa": "Swahili", "zxx": "No linguistic content", "mul": "Multiple languages",
}
