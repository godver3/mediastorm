package plexbridge

import (
	"novastream/internal/jellyfinbridge/dto"
	"path"
	"strconv"
	"strings"
)

// mediaKey names one version of an item. The core's own version ids change
// with every start, the name of a version does not.
func mediaKey(itemID string, sources []dto.MediaSourceInfo, i int) string {
	if i == 0 {
		return itemID + "#v"
	}
	key, same := itemID+"#v:"+sources[i].Name, 1
	for _, before := range sources[1:i] {
		if before.Name == sources[i].Name {
			same++
		}
	}
	if same > 1 {
		key += " (" + strconv.Itoa(same) + ")"
	}
	return key
}

func resolution(width, height int) string {
	switch {
	case width == 0 && height == 0:
		return ""
	case width > 3000 || height > 1600:
		return "4k"
	case width > 1300 || height > 800:
		return "1080"
	case width > 900 || height > 600:
		return "720"
	case height > 500:
		return "576"
	case height > 400:
		return "480"
	}
	return "sd"
}

// frameRate is Plex's name of a frame rate.
func frameRate(fps float64) string {
	switch {
	case fps <= 0:
		return ""
	case fps > 23 && fps < 24.5:
		return "24p"
	case fps >= 24.5 && fps < 25.5:
		return "PAL"
	case fps > 29 && fps < 30.5:
		return "NTSC"
	}
	return strconv.Itoa(int(fps+0.5)) + "p"
}

// codecName is Plex's name of a codec.
func codecName(c string) string {
	switch c = strings.ToLower(c); c {
	case "h265":
		return "hevc"
	case "dts", "dts-hd ma", "dtshd":
		return "dca"
	case "subrip", "webvtt":
		return "srt"
	case "hdmv_pgs_subtitle", "pgssub":
		return "pgs"
	case "dvd_subtitle", "dvdsub":
		return "vobsub"
	case "dvb_subtitle", "dvbsub":
		return "dvb_subtitle"
	}
	return c
}

func containerName(c string) string {
	c = strings.ToLower(strings.TrimPrefix(c, "."))
	if i := strings.IndexByte(c, ','); i > 0 {
		c = c[:i]
	}
	switch c {
	case "matroska", "webm", "":
		return "mkv"
	case "mov", "m4v":
		return "mp4"
	case "ts", "m2ts":
		return "mpegts"
	}
	return c
}

func (s *Server) media(it dto.BaseItemDto, sources []dto.MediaSourceInfo) []*node {
	if len(sources) == 0 {
		sources = []dto.MediaSourceInfo{{ID: it.ID, Container: it.Container}}
	}
	var out []*node
	for i, src := range sources {
		key := mediaKey(it.ID, sources, i)
		id := s.ids.num(key)
		duration := millis(src.RunTimeTicks)
		if duration == 0 {
			duration = millis(it.RunTimeTicks)
		}
		box := containerName(src.Container)
		m, p := el("Media").set("id", id), el("Part").set("id", id)
		m.opt("duration", duration)
		if src.Bitrate != nil {
			m.opt("bitrate", *src.Bitrate/1000)
		}
		ext := box
		if ext == "mpegts" {
			ext = "ts"
		}
		p.set("key", "/library/parts/"+text(id)+"/1/file."+ext).opt("duration", duration)
		name := src.Path
		if name == "" {
			name = it.Name + "." + ext
		}
		p.set("file", "/mediastorm/"+path.Base(strings.ReplaceAll(name, `\`, "/")))
		if src.Size != nil {
			p.opt("size", *src.Size)
		}
		for _, st := range src.MediaStreams {
			describeMedia(m, p, st, src)
			p.add(s.stream(key, st, src))
		}
		m.set("container", box)
		p.set("container", box).set("exists", true).set("accessible", true)
		if i > 0 || len(sources) > 1 {
			m.opt("title", src.Name)
		}
		out = append(out, m.add(p))
	}
	return out
}

func describeMedia(m, p *node, st dto.MediaStream, src dto.MediaSourceInfo) {
	switch st.Type {
	case "Video":
		if m.get("videoCodec") != nil {
			return
		}
		w, h := deref(st.Width), deref(st.Height)
		m.opt("width", w).opt("height", h)
		if w > 0 && h > 0 {
			m.set("aspectRatio", float64(int(float64(w)/float64(h)*100+0.5))/100)
		}
		m.set("videoCodec", codecName(st.Codec)).opt("videoResolution", resolution(w, h))
		if fps := rate(st); fps > 0 {
			m.set("videoFrameRate", frameRate(fps))
		}
		m.opt("videoProfile", strings.ToLower(st.Profile))
		p.opt("videoProfile", strings.ToLower(st.Profile))
	case "Audio":
		if m.get("audioCodec") != nil && !chosen(st, src.DefaultAudioStreamIndex) {
			return
		}
		m.opt("audioChannels", deref(st.Channels)).set("audioCodec", codecName(st.Codec))
	}
}

func rate(st dto.MediaStream) float64 {
	if st.AverageFrameRate != nil && *st.AverageFrameRate > 0 {
		return *st.AverageFrameRate
	}
	if st.RealFrameRate != nil {
		return *st.RealFrameRate
	}
	return 0
}

func chosen(st dto.MediaStream, index *int) bool { return index != nil && *index == st.Index }

func (s *Server) stream(partKey string, st dto.MediaStream, src dto.MediaSourceInfo) *node {
	n := el("Stream").set("id", s.ids.num(partKey+"#s"+strconv.Itoa(st.Index)))
	lang := languageOf(st.Language)
	codec := codecName(st.Codec)
	common := func() {
		n.set("codec", codec).set("index", st.Index)
		if st.BitRate != nil {
			n.opt("bitrate", *st.BitRate/1000)
		}
		if lang.code != "" {
			n.set("language", lang.name).opt("languageTag", lang.tag).set("languageCode", lang.code)
		}
	}
	title := ""
	switch st.Type {
	case "Video":
		n.set("streamType", 1).set("default", true)
		common()
		n.opt("bitDepth", deref(st.BitDepth)).opt("colorPrimaries", st.ColorPrimaries).opt("colorSpace", st.ColorSpace).opt("colorTrc", st.ColorTransfer)
		n.opt("frameRate", rate(st)).opt("height", deref(st.Height))
		if st.Level != nil {
			n.opt("level", int(*st.Level))
		}
		n.opt("profile", strings.ToLower(st.Profile))
		scan := "progressive"
		if st.IsInterlaced {
			scan = "interlaced"
		}
		n.set("scanType", scan).opt("width", deref(st.Width))
		title = resolution(deref(st.Width), deref(st.Height))
		switch title {
		case "4k":
			title = "4K"
		case "", "sd":
			title = "SD"
		default:
			title += "p"
		}
		switch r := st.VideoRangeType; {
		case strings.HasPrefix(r, "DOVI"):
			title += " DoVi"
			n.set("DOVIPresent", true)
		case strings.HasPrefix(r, "HDR10"):
			title += " HDR10"
		case r == "HLG":
			title += " HLG"
		}
		n.set("displayTitle", title).set("extendedDisplayTitle", title+" ("+strings.ToUpper(codec)+strings.TrimRight(" "+st.Profile, " ")+")")
	case "Audio":
		n.set("streamType", 2)
		if chosen(st, src.DefaultAudioStreamIndex) {
			n.set("selected", true)
		}
		n.opt("default", st.IsDefault)
		common()
		n.opt("channels", deref(st.Channels)).opt("audioChannelLayout", st.ChannelLayout).opt("profile", audioProfile(st))
		n.opt("samplingRate", deref(st.SampleRate)).opt("title", st.Title)
		sound := strings.TrimSpace(strings.ToUpper(audioName(codec)) + " " + channels(deref(st.Channels)))
		n.set("displayTitle", lang.name+" ("+sound+")")
		if st.Title != "" {
			n.set("extendedDisplayTitle", st.Title+" ("+lang.name+" "+sound+")")
		} else {
			n.set("extendedDisplayTitle", lang.name+" ("+sound+")")
		}
	case "Subtitle":
		n.set("streamType", 3)
		if chosen(st, src.DefaultSubtitleStreamIndex) {
			n.set("selected", true)
		}
		n.opt("forced", st.IsForced).opt("hearingImpaired", st.IsHearingImpaired)
		common()
		n.opt("title", st.Title)
		if st.IsExternal {
			n.set("key", "/library/streams/"+n.str("id"))
		}
		title = lang.name
		if st.IsForced {
			title += " Forced"
		}
		if st.IsHearingImpaired {
			title += " SDH"
		}
		kind := strings.ToUpper(codec)
		if st.IsExternal {
			kind += " External" // as the real server names a file beside the video
		}
		n.set("displayTitle", title+" ("+kind+")")
		if st.Title != "" {
			title = st.Title + " (" + title + " " + kind + ")"
		} else {
			title += " (" + kind + ")"
		}
		n.set("extendedDisplayTitle", title)
	default:
		return nil
	}
	return n
}

func audioProfile(st dto.MediaStream) string {
	p := strings.ToLower(st.Profile)
	switch {
	case strings.Contains(p, "dts-hd ma"):
		return "ma"
	case strings.Contains(p, "dts-hd hra"):
		return "hra"
	}
	return p
}

func audioName(codec string) string {
	if codec == "dca" {
		return "DTS"
	}
	return codec
}

func channels(n int) string {
	switch n {
	case 0:
		return ""
	case 1:
		return "Mono"
	case 2:
		return "Stereo"
	}
	return strconv.Itoa(n-1) + ".1"
}
