package plexbridge

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// Playback. An app first asks for a decision (is the file played as it is, or
// converted, and how), then loads the file or the conversion's playlist. Both
// come from the core; this file translates the questions and the URLs.

var errNoVersion = errors.New("no playable version")

// resolveWait is how long a decision waits for a title that has to be found
// first. Apps wait longer than the core's own answers do.
const resolveWait = 60 * time.Second

// as makes a request of a playback's client, for URLs that carry only the
// playback's secret.
func (p *play) as(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), callerKey{}, visitor{p.caller, p.entered()}))
}

// versions lists an item's versions as the apps know them (mediaIndex), and
// the key of each.
func versions(it dto.BaseItemDto) ([]dto.MediaSourceInfo, func(i int) string) {
	sources := it.MediaSources
	if len(sources) == 0 {
		sources = []dto.MediaSourceInfo{{ID: it.ID}}
	}
	return sources, func(i int) string { return mediaKey(it.ID, sources, i) }
}

// prepare asks the core to play a version and fills in the playback.
func (s *Server) prepare(r *http.Request, p *play, it dto.BaseItemDto, index int, w wish) error {
	sources, keyOf := versions(it)
	if index >= len(sources) {
		index = 0
	}
	key := keyOf(index)
	pick := s.store.tracks(p.caller.Profile.ID, key)
	audio, subtitle := pick.on(sources[index].MediaStreams)
	ask := map[string]any{
		"IsPlayback": true, "MediaSourceId": sources[index].ID, "EnableDirectPlay": false, "EnableDirectStream": true, "EnableTranscoding": true,
		"DeviceProfile": w.device(),
	}
	askFor := func(name string, index *int) {
		if delete(ask, name); index != nil {
			ask[name] = *index
		}
	}
	askFor("AudioStreamIndex", audio)
	askFor("SubtitleStreamIndex", subtitle)
	if w.maxBitrate > 0 {
		ask["MaxStreamingBitrate"] = w.maxBitrate * 1000
	}
	info, err := s.resolve(r, it.ID, ask)
	if err != nil {
		return err
	}
	if a, sub := pick.on(info.MediaSources[0].MediaStreams); !sameIndex(a, audio) || !sameIndex(sub, subtitle) {
		// Another release than the one known before has them elsewhere.
		askFor("AudioStreamIndex", a)
		askFor("SubtitleStreamIndex", sub)
		if info, err = s.resolve(r, it.ID, ask); err != nil {
			return err
		}
	}
	src := info.MediaSources[0]
	if src.Name = sources[index].Name; src.RunTimeTicks == nil {
		src.RunTimeTicks = it.RunTimeTicks
	}
	pick.apply(&src)
	f, burn := factsOf(src), w.picture(src)
	f.burn = burn > 0
	v := w.judge(f)
	if !v.direct && !s.converts() {
		return errNoVersion
	}
	text := w.embedded(src)
	if v.direct || v.burn {
		text = nil
	}
	if text != nil && w.phone && slices.Contains([]string{"ac3", "eac3", "dca", "truehd"}, factsOf(src).audioCodec()) {
		// Phones say they take these, but stop after the first Matroska
		// segment with one. Where the audio may not be converted, playing goes
		// before the subtitle.
		if s.deps.KeepsAudio != nil && s.deps.KeepsAudio() {
			text = nil
		} else {
			v.audio, v.audioCodec = false, "aac"
		}
	}
	if !v.direct && (!v.video || !v.audio) {
		// What may be copied depends on what this answer says about the
		// version: ask again with it.
		if !v.video {
			ask["AllowVideoStreamCopy"] = false
			if n := w.limit(v); n > 0 {
				ask["MaxStreamingBitrate"] = n
			}
		}
		if !v.audio {
			ask["AllowAudioStreamCopy"] = false
		}
		again, err := s.resolve(r, it.ID, ask)
		if err != nil {
			return err
		}
		info.PlaySessionID, src.TranscodingURL = again.PlaySessionID, again.MediaSources[0].TranscodingURL
	}
	if v.burn && src.TranscodingURL != "" {
		src.TranscodingURL += "&BurnSubtitle=" + strconv.Itoa(burn)
	}
	if text != nil {
		v.embed = textFormat(*text)
		if src.TranscodingURL != "" {
			src.TranscodingURL += "&RepeatConfig=true"
			if !text.IsExternal {
				src.TranscodingURL += "&TextSubtitle=" + strconv.Itoa(text.Index)
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.item.ID != it.ID {
		p.state, p.offset = "", 0 // what was reported is about another title
	}
	p.item, p.part, p.source, p.verdict, p.wish, p.text = it, key, src, v, w, text
	p.coreID, p.stream, p.touched = info.PlaySessionID, src.TranscodingURL, time.Now()
	return nil
}

// picture returns the index of the chosen subtitle if a conversion has to draw
// it into the video: it is a picture itself and has no text to send.
func (w wish) picture(src dto.MediaSourceInfo) int {
	if src.DefaultSubtitleStreamIndex == nil || w.subtitles == "none" || w.subtitles == "sidecar" {
		return 0
	}
	for _, st := range src.MediaStreams {
		if st.Type == "Subtitle" && st.Index == *src.DefaultSubtitleStreamIndex && !st.IsTextSubtitleStream {
			return st.Index
		}
	}
	return 0
}

// resolve repeats PlaybackInfo until the version's streams are known: the core
// answers before a title that must be searched is found.
func (s *Server) resolve(r *http.Request, guid string, ask map[string]any) (dto.PlaybackInfoResponse, error) {
	deadline := time.Now().Add(resolveWait)
	for {
		var info dto.PlaybackInfoResponse
		if err := s.core(r, http.MethodPost, "/items/"+guid+"/playbackinfo", nil, ask, &info); err != nil {
			return info, err
		}
		if len(info.MediaSources) == 0 {
			return info, errNoVersion
		}
		if len(info.MediaSources[0].MediaStreams) > 0 || time.Now().After(deadline) {
			return info, nil
		}
		select {
		case <-r.Context().Done():
			return info, r.Context().Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// pathItem finds the item a path parameter names. Apps send the path alone or
// a whole URL.
func (s *Server) pathItem(r *http.Request, path string) (dto.BaseItemDto, error) {
	if i := strings.Index(path, "/library/metadata/"); i >= 0 {
		key := path[i+len("/library/metadata/"):]
		if j := strings.IndexAny(key, "/?"); j >= 0 {
			key = key[:j]
		}
		if guid, ok := s.guid(key); ok {
			return s.item(r, guid)
		}
	}
	return dto.BaseItemDto{}, coreError(http.StatusBadRequest)
}

// decide opens the playback a decision or start request is about.
func (s *Server) decide(r *http.Request) (*play, error) {
	w := wishOf(r)
	if before := s.plays.find(who(r), w.session); before != nil && param(r, "X-Plex-Client-Profile-Extra") == "" {
		// Some apps describe themselves for the decision only.
		_, old, _ := before.chosen()
		w.profile, w.phone = old.profile, w.phone || old.phone
		if strings.Contains(r.URL.Path, "/universal/start") && w.maxBitrate == 0 && w.width == 0 && w.height == 0 {
			w.maxBitrate, w.width, w.height = old.maxBitrate, old.width, old.height
		}
	}
	if strings.Contains(param(r, "path"), livePath) {
		l := s.liveAt(r, param(r, "path"))
		if l == nil {
			return nil, coreError(http.StatusNotFound)
		}
		return s.decideLive(r, l, w), nil
	}
	it, err := s.pathItem(r, param(r, "path"))
	if err != nil {
		return nil, err
	}
	p := s.plays.open(visitorOf(r), w.session, w.key)
	p.mu.Lock()
	p.live = nil
	p.mu.Unlock()
	return p, s.prepare(r, p, it, w.mediaIndex, w)
}

func (s *Server) handleDecision(w http.ResponseWriter, r *http.Request) {
	p, err := s.decide(r)
	c := container().set("allowSync", false).set("identifier", libraryID)
	if errors.Is(err, errNoVersion) {
		msg := "Neither direct play nor conversion is available."
		reply(w, r, c.set("size", 0).set("generalDecisionCode", 2000).set("generalDecisionText", msg).
			set("directPlayDecisionCode", 3000).set("directPlayDecisionText", msg).set("transcodeDecisionCode", 4000).set("transcodeDecisionText", msg))
		return
	}
	if err != nil {
		s.refuse(w, err)
		return
	}
	p.mu.Lock()
	v, it, src, decided, tuned := p.verdict, p.item, p.source, p.wish.decided, p.live
	p.mu.Unlock()
	if tuned != nil {
		s.sendLiveDecision(w, r, p, tuned)
		return
	}
	const converted = "Direct play not available; Conversion OK."
	switch {
	case v.direct && decided:
		c.set("mdeDecisionCode", v.code).set("mdeDecisionText", v.text)
	case v.direct:
		c.set("directPlayDecisionCode", v.code).set("directPlayDecisionText", v.text).set("generalDecisionCode", v.code).set("generalDecisionText", v.text)
	default:
		c.set("directPlayDecisionCode", v.code).set("directPlayDecisionText", v.text).set("generalDecisionCode", 1001).set("generalDecisionText", converted).
			set("transcodeDecisionCode", 1001).set("transcodeDecisionText", converted)
	}
	c.opt("resourceSession", p.caller.DeviceID)
	sec := s.sectionOf(r, s.sections(r), it)
	if sec.num != 0 {
		c.set("librarySectionID", sec.num).set("librarySectionTitle", sec.title).set("librarySectionUUID", sec.uuid())
	}
	n := s.metadata(it, view{section: sec, rich: true, sources: []dto.MediaSourceInfo{src}})
	s.mark(n, p)
	reply(w, r, c.add(n))
}

// refuse answers a request for something that cannot play. Apps repeat a
// temporary failure, so only those get one.
func (s *Server) refuse(w http.ResponseWriter, err error) {
	var ce coreError
	if errors.As(err, &ce) && ce >= 400 && ce < 500 {
		fail(w, http.StatusBadRequest)
		return
	}
	if errors.Is(err, errNoVersion) {
		fail(w, http.StatusNotFound)
		return
	}
	failWith(w, err)
}

// mark reduces an item to the version being played and says how it is
// delivered.
func (s *Server) mark(n *node, p *play) {
	p.mu.Lock()
	v, w, key, src := p.verdict, p.wish, p.part, p.source
	p.mu.Unlock()
	id := s.ids.num(key)
	for _, m := range n.all("Media") {
		m.set("id", id).set("selected", true)
		for _, part := range m.all("Part") {
			part.set("id", id).set("selected", true)
			s.markPart(m, part, key, src, v, w)
		}
	}
}

func (s *Server) markPart(m, part *node, key string, src dto.MediaSourceInfo, v verdict, w wish) {
	streams := part.all("Stream")
	i := 0
	for _, st := range src.MediaStreams { // ids belong to this version, not the first
		if st.Type != "Video" && st.Type != "Audio" && st.Type != "Subtitle" {
			continue
		}
		if i < len(streams) {
			id := s.ids.num(key + "#s" + strconv.Itoa(st.Index))
			streams[i].set("id", id)
			if streams[i].get("key") != nil {
				streams[i].set("key", "/library/streams/"+text(id))
			}
		}
		i++
	}
	if v.direct {
		part.set("decision", "directplay")
		if i := strings.LastIndexByte(part.str("key"), '/'); i > 0 {
			part.set("key", "/library/parts/"+part.str("id")+"/1"+part.str("key")[i:])
		}
		for _, st := range streams {
			st.set("location", "direct")
		}
		return
	}
	box, video, audio := "mpegts", "segments-av", "segments-av"
	if w.protocol == "dash" {
		box, video, audio = "mp4", "segments-video", "segments-audio"
	} else if v.embed != "" {
		box = "mkv"
	}
	name := resolution(v.width, v.height)
	if name != "" && name != "4k" && name != "sd" {
		name += "p"
	}
	bitrate := int64(0)
	if src.Bitrate != nil {
		bitrate = int64(*src.Bitrate) / 1000
	}
	if w.maxBitrate > 0 && bitrate > w.maxBitrate {
		bitrate = w.maxBitrate
	}
	for _, x := range []*node{m, part} {
		for _, drop := range []string{"key", "file", "size", "exists", "accessible", "aspectRatio"} {
			x.unset(drop)
		}
		x.set("container", box).set("protocol", w.protocol).opt("width", v.width).opt("height", v.height).opt("bitrate", bitrate)
		if box == "mp4" {
			x.set("optimizedForStreaming", true)
		}
	}
	m.set("videoCodec", v.videoCodec).opt("videoResolution", name).set("audioCodec", v.audioCodec)
	part.set("decision", "transcode")
	var keep []*node
	for _, st := range streams {
		switch st.num("streamType") {
		case 1:
			st.set("codec", v.videoCodec).opt("width", v.width).opt("height", v.height).set("decision", copied(v.video)).set("location", video)
		case 2:
			if st.get("selected") == nil {
				continue // a conversion has one audio track
			}
			st.set("codec", v.audioCodec).set("decision", copied(v.audio)).set("location", audio)
			if n := st.num("channels"); !v.audio && n > 2 {
				st.set("channels", 2)
				m.set("audioChannels", 2)
			}
		case 3:
			if st.get("selected") == nil || w.subtitles == "none" && w.protocol == "dash" {
				continue
			}
			switch {
			case w.subtitles == "none": // the app shows it itself
				st.set("ignore", true).set("decision", "ignore").set("location", "sidecar-subs")
			case v.burn:
				st.set("decision", "burn").set("location", video)
			case v.embed != "":
				st.set("decision", copied(st.str("codec") == v.embed)).set("codec", v.embed).set("format", v.embed).set("location", video)
			default:
				st.set("codec", "ass").set("container", "ass").set("format", "ass").set("decision", "transcode").set("location", "segments-subs")
			}
		}
		keep = append(keep, st)
	}
	part.kids = keep
}

func copied(yes bool) string {
	if yes {
		return "copy"
	}
	return "transcode"
}
