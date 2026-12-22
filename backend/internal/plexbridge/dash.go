package plexbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DASH for Plex in the browser. The core makes HLS with picture and sound in
// one segment; DASH players want them apart. The manifest is made from the
// HLS playlist, and every segment is split on request: ffmpeg repacks one
// track of it, which takes no decoding.

type dashStream struct {
	names  []string  // HLS segment files
	starts []float64 // seconds
	total  float64
	header string // name of the HLS init segment, if any

	mu     sync.Mutex
	inits  [2][]byte
	prefix []byte // the HLS init segment
}

// parseSegments reads an HLS media playlist.
func parseSegments(body []byte) *dashStream {
	d := &dashStream{}
	length := 0.0
	for _, line := range strings.Split(string(relink(body, "")), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			if m := uriAttr.FindStringSubmatch(line); m != nil {
				d.header = m[1]
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			v, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			length, _ = strconv.ParseFloat(v, 64)
		case line != "" && !strings.HasPrefix(line, "#"):
			d.names, d.starts = append(d.names, line), append(d.starts, d.total)
			d.total += length
		}
	}
	return d
}

// at is the segment that plays at a time in seconds.
func (d *dashStream) at(seconds float64) int {
	n := 0
	for n < len(d.starts)-1 && d.starts[n+1] <= seconds {
		n++
	}
	return n
}

func (s *Server) dashOf(r *http.Request, p *play) (*dashStream, error) {
	p.mu.Lock()
	d, file := p.dash, p.file
	p.mu.Unlock()
	if d != nil {
		return d, nil
	}
	body, code := s.fetch(r, p, file)
	if code == http.StatusOK && bytes.Contains(body, []byte("#EXT-X-STREAM-INF")) {
		for _, line := range strings.Split(string(relink(body, "")), "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				body, code = s.fetch(r, p, line)
				break
			}
		}
	}
	if code != http.StatusOK {
		return nil, coreError(max(code, 500))
	}
	if d = parseSegments(body); len(d.names) == 0 {
		return nil, fmt.Errorf("the stream has no segments")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dash == nil {
		p.dash = d
	}
	return p.dash, nil
}

func (s *Server) sendManifest(w http.ResponseWriter, r *http.Request, p *play) {
	d, err := s.dashOf(r, p)
	if err != nil {
		s.refuse(w, err)
		return
	}
	// The codec names come from a real segment: the one the player will ask
	// for first, so that no encoder starts at a place nobody watches.
	v, wish, _ := p.chosen()
	first := d.at(wish.offset)
	var codecs [2]string
	for i := range codecs {
		init, err := s.initOf(r, p, d, first, i)
		if errors.Is(err, errNoTrack) && i == 1 {
			break // a film without sound
		}
		if err != nil {
			s.refuse(w, err)
			return
		}
		codecs[i] = codecString(init)
	}
	length := fmt.Sprintf("PT%.3fS", d.total)
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" profiles="urn:mpeg:dash:profile:isoff-live:2011" type="static" mediaPresentationDuration="%s" minBufferTime="PT10S">
	<Period start="PT0S" id="0" duration="%s">
`, length, length)
	base := "session/" + url.PathEscape(p.session) + "/" + p.secret
	for i, kind := range []string{"video", "audio"} {
		if codecs[i] == "" {
			continue
		}
		fmt.Fprintf(&b, "\t\t<AdaptationSet segmentAlignment=\"true\" contentType=\"%s\">\n\t\t\t<SegmentTemplate timescale=\"1000\" initialization=\"%s/$RepresentationID$/header\" media=\"%s/$RepresentationID$/$Number$.m4s\" startNumber=\"0\">\n\t\t\t\t<SegmentTimeline>\n", kind, base, base)
		for n, start := range d.starts {
			end := d.total
			if n+1 < len(d.starts) {
				end = d.starts[n+1]
			}
			from, to := int64(start*1000+0.5), int64(end*1000+0.5)
			fmt.Fprintf(&b, "\t\t\t\t\t<S t=\"%d\" d=\"%d\"/>\n", from, to-from)
		}
		b.WriteString("\t\t\t\t</SegmentTimeline>\n\t\t\t</SegmentTemplate>\n")
		fmt.Fprintf(&b, "\t\t\t<Representation id=\"%d\" mimeType=\"%s/mp4\" codecs=\"%s\"", i, kind, codecs[i])
		if kind == "video" {
			fmt.Fprintf(&b, " bandwidth=\"%d\"", p.peak())
			if v.width > 0 && v.height > 0 {
				fmt.Fprintf(&b, " width=\"%d\" height=\"%d\"", v.width, v.height)
			}
			b.WriteString("/>\n")
		} else {
			b.WriteString(p.soundIn(v.audio))
		}
		b.WriteString("\t\t</AdaptationSet>\n")
	}
	b.WriteString("\t</Period>\n</MPD>\n")
	send(w, r, "application/dash+xml", b.Bytes())
}

// handleDash serves a track's init segment ("header") or one of its segments.
func (s *Server) handleDash(w http.ResponseWriter, r *http.Request) {
	p, _ := s.streaming(w, r)
	if p == nil {
		return
	}
	track := 0
	if pathVar(r, "track") == "1" {
		track = 1
	}
	if _, _, l := p.chosen(); l != nil {
		s.sendLiveSegment(w, p.as(r), p, l, track, pathVar(r, "file"))
		return
	}
	d, err := s.dashOf(r, p)
	if err != nil {
		failWith(w, err)
		return
	}
	var body []byte
	if file := pathVar(r, "file"); file == "header" {
		body, err = s.initOf(r, p, d, 0, track)
	} else {
		n, perr := strconv.Atoi(strings.TrimSuffix(file, ".m4s"))
		if perr != nil || n < 0 || n >= len(d.names) {
			fail(w, http.StatusNotFound)
			return
		}
		if _, body, err = s.track(r, p, d, n, track); errors.Is(err, errNoTrack) {
			var init []byte
			if init, err = s.initOf(r, p, d, n, track); err == nil {
				body = emptyFragment(init, d.starts[n], d.end(n)-d.starts[n])
			}
		}
	}
	if err != nil {
		if r.Context().Err() == nil {
			log.Printf("[plex-bridge] dash %s: %v", r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:], err)
		}
		failWith(w, err)
		return
	}
	send(w, r, []string{"video/mp4", "audio/mp4"}[track], body)
}

// end is where segment n ends, in seconds.
func (d *dashStream) end(n int) float64 {
	if n+1 < len(d.starts) {
		return d.starts[n+1]
	}
	return d.total
}

// initOf returns a track's init segment, made from segment n. A track that is
// not in there (sound that begins late) is looked for in the middle.
func (s *Server) initOf(r *http.Request, p *play, d *dashStream, n, track int) ([]byte, error) {
	d.mu.Lock()
	init := d.inits[track]
	d.mu.Unlock()
	if init != nil {
		return init, nil
	}
	init, _, err := s.track(r, p, d, n, track)
	if middle := d.at(d.total / 2); errors.Is(err, errNoTrack) && middle != n {
		init, _, err = s.track(r, p, d, middle, track)
	}
	return init, err
}

// segment loads an HLS segment, with the init segment it needs in front.
func (s *Server) segment(r *http.Request, p *play, d *dashStream, n int) ([]byte, error) {
	data, code := s.fetch(r, p, d.names[n])
	if code != http.StatusOK {
		return nil, coreError(max(code, 500))
	}
	if d.header != "" {
		d.mu.Lock()
		prefix := d.prefix
		d.mu.Unlock()
		if prefix == nil {
			if prefix, code = s.fetch(r, p, d.header); code != http.StatusOK {
				return nil, coreError(max(code, 500))
			}
			d.mu.Lock()
			d.prefix = prefix
			d.mu.Unlock()
		}
		data = append(append(make([]byte, 0, len(prefix)+len(data)), prefix...), data...)
	}
	return data, nil
}

// track repacks one track of an HLS segment as fragmented MP4 and returns its
// init part and its fragments.
func (s *Server) track(r *http.Request, p *play, d *dashStream, n, track int) (init, media []byte, err error) {
	data, err := s.segment(r, p, d, n)
	if err != nil {
		return nil, nil, err
	}
	shift := 0.0
	if d.header == "" { // MPEG-TS
		shift = -mpegtsStart
	}
	init, media, err = s.repack(r, data, track, shift)
	if err != nil {
		return nil, nil, fmt.Errorf("repack segment %d: %w", n, err)
	}
	d.mu.Lock()
	if d.inits[track] == nil {
		d.inits[track] = init
	}
	d.mu.Unlock()
	return init, media, nil
}

// errNoTrack: a segment has the other track only. MPEG-TS may still name both.
var errNoTrack = errors.New("the segment lacks the track")

// repack makes one track of a segment fragmented MP4, its times moved by
// shift seconds.
func (s *Server) repack(r *http.Request, data []byte, track int, shift float64) (init, media []byte, err error) {
	init, media, err = s.repackOne(r, data, track, shift)
	if err != nil && r.Context().Err() == nil {
		if _, _, other := s.repackOne(r, data, 1-track, shift); other == nil {
			err = errNoTrack
		}
	}
	return init, media, err
}

func (s *Server) repackOne(r *http.Request, data []byte, track int, shift float64) (init, media []byte, err error) {
	args := []string{"-v", "error", "-nostdin", "-copyts", "-i", "pipe:0", "-map", []string{"0:v:0", "0:a:0"}[track], "-c", "copy",
		"-avoid_negative_ts", "disabled", "-muxdelay", "0", "-muxpreload", "0",
		"-f", "mp4", "-movflags", "+frag_keyframe+empty_moov+default_base_moof+delay_moov+frag_discont", "-use_editlist", "0", "-bitexact"}
	if shift != 0 {
		args = append(args, "-output_ts_offset", strconv.FormatFloat(shift, 'f', 6, 64))
	}
	if track == 1 && tsNames(data, 0x0f) { // AAC has a header of its own in MPEG-TS
		args = append(args, "-bsf:a", "aac_adtstoasc")
	}
	if track == 0 {
		args = append(args, "-video_track_timescale", "90000")
		if holdsHEVC(data) { // Safari plays it by this name only
			args = append(args, "-tag:v", "hvc1")
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.ffmpeg(), append(args, "pipe:1")...)
	var out, problem bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(data), &out, &problem
	err = cmd.Run()
	if init, media = splitInit(out.Bytes()); err != nil && len(media) == 0 {
		return nil, nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(problem.String()))
	}
	if len(init) == 0 || len(media) == 0 {
		return nil, nil, errors.New("nothing of the track")
	}
	return init, media, nil
}

// soundIn describes a playback's sound in a manifest. An encoder makes it
// stereo.
func (p *play) soundIn(copied bool) string {
	rate, layout := 48000, 2
	p.mu.Lock()
	src := p.source
	p.mu.Unlock()
	if copied {
		for _, st := range src.MediaStreams {
			if st.Type != "Audio" || src.DefaultAudioStreamIndex != nil && st.Index != *src.DefaultAudioStreamIndex {
				continue
			}
			if n := deref(st.SampleRate); n > 0 {
				rate = n
			}
			switch n := deref(st.Channels); {
			case n > 0 && n < 7:
				layout = n
			case n == 8:
				layout = 7 // how the standard numbers 7.1
			}
			break
		}
	}
	return fmt.Sprintf(" bandwidth=\"192000\" audioSamplingRate=\"%d\">\n\t\t\t\t<AudioChannelConfiguration schemeIdUri=\"urn:mpeg:dash:23003:3:audio_channel_configuration:2011\" value=\"%d\"/>\n\t\t\t</Representation>\n", rate, layout)
}

func (s *Server) ffmpeg() string {
	if s.deps.FFmpeg != nil {
		if path := strings.TrimSpace(s.deps.FFmpeg()); path != "" {
			return path
		}
	}
	return "ffmpeg"
}
