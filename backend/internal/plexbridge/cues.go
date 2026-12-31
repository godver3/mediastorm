package plexbridge

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
)

// cue is one line of a text subtitle, its times in ms from the beginning of
// the title. The text of a styled one is an ASS event without its times:
// "Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text".
type cue struct {
	from, to int64
	text     string
}

var (
	srtTimes = regexp.MustCompile(`^\s*(?:(\d+):)?(\d{1,2}):(\d{2})[,.](\d{1,3})\s*-->\s*(?:(\d+):)?(\d{1,2}):(\d{2})[,.](\d{1,3})`)
	assTime  = regexp.MustCompile(`^\s*(\d+):(\d{1,2}):(\d{2})[.,](\d{1,3})\s*$`)
)

// millisecond turns the parts of a time into ms; the fraction may have one to
// three digits.
func millisecond(h, m, s, fraction string) int64 {
	n := func(v string) int64 {
		i, _ := strconv.ParseInt(v, 10, 64)
		return i
	}
	return ((n(h)*60+n(m))*60+n(s))*1000 + n((fraction + "00")[:3])
}

// parseSRT reads SubRip, also several files in one.
func parseSRT(body string) []cue {
	lines := strings.Split(strings.ReplaceAll(body, "\r", ""), "\n")
	var out []cue
	for i := 0; i < len(lines); {
		m := srtTimes.FindStringSubmatch(lines[i])
		if i++; m == nil {
			continue
		}
		// The text may contain empty lines: it goes on to the next cue, whose
		// number is not part of it.
		start, next := i, false
		for i < len(lines) && !next {
			if next = srtTimes.MatchString(lines[i]); !next {
				i++
			}
		}
		end := i
		if next && end > start {
			if _, err := strconv.Atoi(strings.TrimSpace(lines[end-1])); err == nil {
				end--
			}
		}
		c := cue{millisecond(m[1], m[2], m[3], m[4]), millisecond(m[5], m[6], m[7], m[8]), strings.Trim(strings.Join(lines[start:end], "\n"), "\n ")}
		if c.text != "" && c.to > c.from {
			out = append(out, c)
		}
	}
	return out
}

// parseASS reads a script, also several copies of one: what comes before its
// first line, and the lines.
func parseASS(body string) (header string, out []cue) {
	body = strings.ReplaceAll(strings.TrimPrefix(body, "\xef\xbb\xbf"), "\r", "")
	begun, before := false, 0
	for _, line := range strings.SplitAfter(body, "\n") {
		event, ok := strings.CutPrefix(line, "Dialogue:")
		if begun = begun || ok || strings.HasPrefix(line, "Comment:"); !begun {
			before += len(line)
		}
		if !ok {
			continue
		}
		f := strings.SplitN(strings.TrimRight(event, "\n"), ",", 4) // layer, start, end, the rest
		if len(f) < 4 {
			continue
		}
		from, to := assTime.FindStringSubmatch(f[1]), assTime.FindStringSubmatch(f[2])
		if from == nil || to == nil {
			continue
		}
		layer := strings.TrimPrefix(strings.TrimSpace(f[0]), "Marked=")
		c := cue{millisecond(from[1], from[2], from[3], from[4]), millisecond(to[1], to[2], to[3], to[4]), layer + "," + f[3]}
		if c.to > c.from {
			out = append(out, c)
		}
	}
	return strings.TrimRight(body[:before], "\n") + "\n", out
}

// cues are the lines of the embedded subtitle that are known by now, and the
// header of a styled one. The core writes those of a track in the file while
// it makes the segments; a subtitle of its own is read once.
func (s *Server) cues(r *http.Request, p *play, m *matroska) (header string, list []cue, err error) {
	read := func(body string) (string, []cue) {
		if m.styled {
			return parseASS(body)
		}
		return "", parseSRT(body)
	}
	if !m.external {
		body, code := s.fetch(r, p, "cues")
		if code != http.StatusOK {
			return "", nil, fmt.Errorf("the core answered %d", code)
		}
		header, list = read(string(body))
		return header, list, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.read {
		format := "srt"
		if m.styled {
			format = "ass"
		}
		rec := httptest.NewRecorder()
		s.deps.Core.ServeAs(rec, s.subtitleRequest(r, p, m.index, format), p.caller)
		if rec.Code != http.StatusOK {
			return "", nil, fmt.Errorf("the core answered %d", rec.Code)
		}
		m.script, m.lines = read(rec.Body.String())
		m.read = true
	}
	return m.script, m.lines, nil
}
