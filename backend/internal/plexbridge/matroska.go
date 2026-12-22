package plexbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// Matroska for the apps on Android. They ask for HLS with Matroska segments
// and expect a text subtitle inside them: they never load one that comes
// separately, so with MPEG-TS it is missing from the picture. The core makes
// MPEG-TS and writes the subtitle's lines next to it; ffmpeg repacks a segment
// on request, which takes no decoding, and the lines are added here. Without
// a subtitle the segments stay as they are.

type matroska struct {
	index    int // of the subtitle in the version
	styled   bool
	external bool
	language string

	mu     sync.Mutex
	header []byte
	read   bool        // an external subtitle, whose
	script string      // header and
	lines  []cue       // lines these are
	last   int         // the segment sent last
	sent   map[cue]int // the segment that brought a line
	order  map[cue]int // the number of a styled line
}

// mpegtsStart is the time ffmpeg's MPEG-TS begins with, in seconds: the start
// of the title.
const mpegtsStart = 1.4

// embedded returns the chosen subtitle if a conversion carries it as text in
// its segments.
func (w wish) embedded(src dto.MediaSourceInfo) *dto.MediaStream {
	if src.DefaultSubtitleStreamIndex == nil || w.protocol != "hls" || w.subtitles != "auto" && w.subtitles != "embedded" {
		return nil
	}
	t := w.profile.target(w.protocol)
	if !slices.Contains(t.container, "mkv") {
		return nil
	}
	for i := range src.MediaStreams {
		st := &src.MediaStreams[i]
		if st.Type != "Subtitle" || st.Index != *src.DefaultSubtitleStreamIndex || !st.IsTextSubtitleStream {
			continue
		}
		if slices.Contains(t.subtitle, textFormat(*st)) {
			return st
		}
	}
	return nil
}

// textFormat is the form a text subtitle has in Matroska. The core converts the
// older SSA of a track to ASS, but not that of a file.
func textFormat(st dto.MediaStream) string {
	if c := codecName(st.Codec); c == "ass" || c == "ssa" && !st.IsExternal {
		return "ass"
	}
	return "srt"
}

func newMatroska(st dto.MediaStream) *matroska {
	return &matroska{index: st.Index, styled: textFormat(st) == "ass", external: st.IsExternal, language: languageOf(st.Language).code,
		last: -1, sent: map[cue]int{}, order: map[cue]int{}}
}

// restart is for a player that begins anew: it has none of the lines.
func (m *matroska) restart() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last, m.sent = -1, map[cue]int{}
}

var (
	codecsAttr  = regexp.MustCompile(`,CODECS="[^"]*"|CODECS="[^"]*",`)
	versionLine = regexp.MustCompile(`(?m)^#EXT-X-VERSION:\d+$`)
	mapLine     = regexp.MustCompile(`(?m)^#EXT-X-MAP:.*\n`)
)

// matroskaPlaylist gives the core's playlist the header of the Matroska
// segments. Codec names in a master playlist would leave the subtitle out:
// apps then ignore a track that is not named.
func matroskaPlaylist(body []byte) []byte {
	body = mapLine.ReplaceAll(codecsAttr.ReplaceAll(body, nil), nil)
	if i := bytes.Index(body, []byte("#EXTINF:")); i >= 0 {
		body = slices.Concat(body[:i], []byte("#EXT-X-MAP:URI=\"header\"\n"), body[i:])
		body = versionLine.ReplaceAll(body, []byte("#EXT-X-VERSION:7"))
	}
	return body
}

// sendMatroska serves the header or a segment.
func (s *Server) sendMatroska(w http.ResponseWriter, r *http.Request, p *play, m *matroska, file string) {
	body, err := s.matroskaFile(r, p, m, file)
	if err != nil {
		if r.Context().Err() == nil {
			log.Printf("[plex-bridge] matroska %s: %v", file, err)
		}
		failWith(w, err)
		return
	}
	kind := "video/x-matroska"
	if file == "header" {
		kind = "application/octet-stream"
	}
	send(w, r, kind, body...)
}

// matroskaFile returns a file in parts: a segment of a 4K film is large enough
// not to be copied once more.
func (s *Server) matroskaFile(r *http.Request, p *play, m *matroska, file string) ([][]byte, error) {
	m.mu.Lock()
	header := m.header
	m.mu.Unlock()
	if file == "header" && header != nil {
		return [][]byte{header}, nil
	}
	d, err := s.dashOf(r, p)
	if err != nil {
		return nil, err
	}
	n := slices.Index(d.names, file)
	if file == "header" {
		_, wish, _ := p.chosen()
		n = d.at(wish.offset)
	} else if n < 0 { // a file that still grows has more by now
		p.mu.Lock()
		p.dash = nil
		p.mu.Unlock()
		if d, err = s.dashOf(r, p); err != nil {
			return nil, err
		}
		if n = slices.Index(d.names, file); n < 0 {
			return nil, coreError(http.StatusNotFound)
		}
	}
	c, err := s.repacked(r, p, d, n)
	if file == "header" && c.lacks != "" {
		// The header names picture and sound. Where one of them begins late or
		// ends early, the middle of the title has both. Without an answer from
		// there the app has to ask again: the header is kept, and one without
		// the sound would silence the rest.
		var middle content
		if middle, err = s.repacked(r, p, d, d.at(d.total/2)); err == nil && (middle.lacks == "" || c.lacks != "sound") {
			c = middle
		}
		if err == nil && c.lacks == "picture" {
			err = errors.New("no segment with a picture for the header")
		}
	}
	if err != nil {
		return nil, err
	}
	// Asked for after the segment: the core has written its lines by now.
	script, cues, err := s.cues(r, p, m)
	if err != nil { // the picture goes on without
		log.Printf("[plex-bridge] matroska %s: subtitle %d: %v", file, m.index, err)
	}
	if file == "header" {
		if m.styled && !strings.Contains(script, "[") {
			script = assBegin + assHead
		}
		header = matroskaHeader(c.ebml, c.info, c.tracks, m.styled, m.language, script)
		if err == nil { // else the next one may have the styles
			m.mu.Lock()
			m.header = header
			m.mu.Unlock()
		}
		return [][]byte{header}, nil
	}
	end := d.total
	if n+1 < len(d.starts) {
		end = d.starts[n+1]
	}
	return m.fill(n, int64(d.starts[n]*1000), int64(end*1000), c.media, cues), nil
}

// fill puts the lines of segment n, which plays from start to end (ms), in
// front of the media they begin with.
func (m *matroska) fill(n int, start, end int64, media []cluster, cues []cue) (out [][]byte) {
	at := 0
	for _, c := range m.due(n, start, end, cues) {
		for at+1 < len(media) && media[at+1].from <= c.from {
			out = append(out, media[at].data)
			at++
		}
		out = append(out, cueCluster(c.from, c.to, c.text))
	}
	for ; at < len(media); at++ {
		out = append(out, media[at].data)
	}
	return out
}

// due picks the lines to send with segment n: all that are on screen during
// it, unless a segment before it brought them. That includes one that began
// before the place a player jumped to, if the core has it (its run reads an MKV
// from there on; the real server has only such lines either), and one written
// too late for the segment it begins in. A jump to the very segment that would
// have come next looks like playing on; then a line that began before it is
// missing. A styled line gets its number in front: players drop one whose
// number they have seen.
func (m *matroska) due(n int, start, end int64, cues []cue) []cue {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n != m.last && n != m.last+1 { // a jump: the player threw away what it had
		m.sent = map[cue]int{}
	}
	m.last = n
	var out []cue
	now := map[cue]bool{}
	for _, c := range cues {
		if c.from >= end || c.to <= start {
			continue
		}
		if in, ok := m.sent[c]; ok && in < n || now[c] {
			continue
		}
		m.sent[c], now[c] = n, true
		if m.styled {
			number, ok := m.order[c]
			if !ok {
				number = len(m.order)
				m.order[c] = number
			}
			c.text = strconv.Itoa(number) + "," + c.text
		}
		out = append(out, c)
	}
	slices.SortStableFunc(out, func(a, b cue) int { return int(a.from - b.from) })
	return out
}

// content is a segment as Matroska.
type content struct {
	ebml, info, tracks []byte
	media              []cluster
	lacks              string // "picture", "sound" or "both", if it has none
}

// repacked is segment n as Matroska. Where the sound is shorter than the
// picture or the other way round, MPEG-TS still names both, but nothing
// describes the one that is missing, and ffmpeg refuses: such a segment is
// made of the other alone.
func (s *Server) repacked(r *http.Request, p *play, d *dashStream, n int) (content, error) {
	data, err := s.segment(r, p, d, n)
	if err != nil {
		return content{}, err
	}
	mpegts := d.header == ""
	c, err := s.toMatroska(r, data, mpegts, "-map", "0:v:0", "-map", "0:a:0?")
	if err == nil || r.Context().Err() != nil {
		return c, err
	}
	if c, e := s.toMatroska(r, data, mpegts, "-map", "0:v:0"); e == nil {
		c.lacks = "sound"
		return c, nil
	}
	if c, e := s.toMatroska(r, data, mpegts, "-map", "0:a:0"); e == nil {
		c.lacks = "picture"
		for _, x := range c.media {
			renumber(x.data, soundTrack)
		}
		return c, nil
	}
	return content{lacks: "both"}, fmt.Errorf("repack: %w", err)
}

// toMatroska repacks tracks of a segment, their times counted from the start
// of the title.
func (s *Server) toMatroska(r *http.Request, data []byte, mpegts bool, tracks ...string) (c content, err error) {
	b, err := s.remux(r, data, mpegts, tracks)
	if err == nil {
		c.ebml, c.info, c.tracks, c.media, err = splitMatroska(b)
	}
	return c, err
}

func (s *Server) remux(r *http.Request, data []byte, mpegts bool, tracks []string) ([]byte, error) {
	args := slices.Concat([]string{"-v", "error", "-nostdin", "-copyts", "-i", "pipe:0"}, tracks, []string{"-c", "copy", "-avoid_negative_ts", "disabled", "-bitexact"})
	if mpegts {
		args = append(args, "-output_ts_offset", fmt.Sprint(-mpegtsStart))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	// Into a file: the muxer learns the format of AAC from its first packet
	// and goes back to write it down.
	out, err := os.CreateTemp("", "plex-segment-*.mkv")
	if err != nil {
		return nil, err
	}
	_ = out.Close()
	defer os.Remove(out.Name())
	cmd := exec.CommandContext(ctx, s.ffmpeg(), append(args, "-f", "matroska", "-write_crc32", "0", "-cluster_time_limit", "1000", "-y", out.Name())...)
	var problem bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(data), &problem
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(problem.String()))
	}
	return os.ReadFile(out.Name())
}
