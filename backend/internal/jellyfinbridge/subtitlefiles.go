package jellyfinbridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/localmedia"
)

// Subtitle files next to a local video are streams of it, as on the server:
// external ones, with the indexes after the file's own.

// maxSubtitleFile bounds a subtitle file read into memory.
const maxSubtitleFile = 5 << 20

// addSubtitleFiles lists the subtitle files of a local video in its media
// source. ASS and SSA go out as such to clients whose profile takes them, as
// WebVTT to the others (see vodMediaSource for embedded tracks).
func (s *Server) addSubtitleFiles(r *http.Request, p *principal, sess *playSession, streamPath string, deviceProfile json.RawMessage, source *dto.MediaSourceInfo) {
	if s.deps.SubtitleFiles == nil {
		return
	}
	files := s.deps.SubtitleFiles(r.Context(), streamPath)
	if len(files) == 0 || len(source.MediaStreams) == 0 {
		return
	}
	next := 0
	for _, st := range source.MediaStreams {
		next = max(next, st.Index+1)
	}
	byIndex := map[int]localmedia.SubtitleFile{}
	q := url.Values{"ApiKey": {p.Session.Token}, "PlaySessionId": {sess.ID}}
	for i, f := range files {
		index := next + i
		byIndex[index] = f
		attrs := []string{languageName(f.Language)}
		if f.SDH {
			attrs = append(attrs, "Hearing Impaired")
		}
		if f.Forced {
			attrs = append(attrs, "Forced")
		}
		codec, ext := f.Codec, "vtt"
		if codec == "ass" || codec == "ssa" {
			if takesExternalSubtitle(deviceProfile, codec) {
				ext = codec
			} else {
				codec = "webvtt" // converted for this client
			}
		}
		source.MediaStreams = append(source.MediaStreams, dto.MediaStream{
			Type: "Subtitle", Index: index, Codec: codec, Language: cultureLanguage(f.Language), Title: f.Title,
			DisplayTitle: streamTitle(f.Title, append(attrs, subtitleFormatName(f.Codec), "External")),
			IsForced:     f.Forced, IsHearingImpaired: f.SDH, IsExternal: true, IsTextSubtitleStream: true, SupportsExternalStream: true,
			DeliveryMethod: "External", Path: f.Name,
			IsDefault:   source.DefaultSubtitleStreamIndex != nil && *source.DefaultSubtitleStreamIndex == index,
			DeliveryURL: fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.%s?%s", sess.ItemID, sess.MediaSourceID, index, ext, q.Encode()),
		})
	}
	sess.mu.Lock()
	sess.subtitleFiles = byIndex
	sess.mu.Unlock()
}

// serveSubtitleFile answers a subtitle request for one of these files.
func serveSubtitleFile(w http.ResponseWriter, f localmedia.SubtitleFile, want string) {
	info, err := os.Stat(f.Path)
	if err == nil && info.Size() > maxSubtitleFile {
		log.Printf("[jellyfin-bridge] subtitle file %s: %d bytes, more than %d", f.Name, info.Size(), maxSubtitleFile)
	}
	if err != nil || info.Size() > maxSubtitleFile {
		writeError(w, http.StatusNotFound, "Subtitles not available")
		return
	}
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		writeError(w, http.StatusNotFound, "Subtitles not available")
		return
	}
	body, ok := convertSubtitle(subtitleText(raw, f.Language), f.Codec, want)
	if !ok {
		writeError(w, http.StatusNotFound, "Subtitle stream not available in this format")
		return
	}
	newSubtitleTrickle(w, want).finish(body)
}

// legacyCodePages are the code pages old subtitle files of a language use.
var legacyCodePages = map[string]encoding.Encoding{
	"rus": charmap.Windows1251, "ukr": charmap.Windows1251, "bel": charmap.Windows1251, "bul": charmap.Windows1251,
	"srp": charmap.Windows1251, "mkd": charmap.Windows1251,
	"pol": charmap.Windows1250, "ces": charmap.Windows1250, "slk": charmap.Windows1250, "hun": charmap.Windows1250,
	"hrv": charmap.Windows1250, "slv": charmap.Windows1250, "ron": charmap.Windows1250, "bos": charmap.Windows1250,
	"ell": charmap.Windows1253, "tur": charmap.Windows1254, "heb": charmap.Windows1255, "ara": charmap.Windows1256,
	"fas": charmap.Windows1256, "est": charmap.Windows1257, "lav": charmap.Windows1257, "lit": charmap.Windows1257,
	"vie": charmap.Windows1258, "tha": charmap.Windows874,
	"zho": simplifiedchinese.GB18030, "jpn": japanese.ShiftJIS, "kor": korean.EUCKR,
}

// subtitleText decodes a file: UTF-16 (with its mark, or recognised by its
// zero bytes), UTF-8 (also with a few broken bytes), else the old Windows code
// page of its language (Western European when the name gives none).
func subtitleText(raw []byte, lang string) string {
	switch {
	case bytes.HasPrefix(raw, []byte{0xFF, 0xFE}), bytes.HasPrefix(raw, []byte{0xFE, 0xFF}):
		if out, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder().Bytes(raw); err == nil {
			raw = out
		}
	case utf16Order(raw) != nil:
		if out, err := unicode.UTF16(*utf16Order(raw), unicode.IgnoreBOM).NewDecoder().Bytes(raw); err == nil {
			raw = out
		}
	case !utf8.Valid(raw) && mostlyUTF8(raw):
		raw = bytes.ToValidUTF8(raw, []byte("\uFFFD"))
	case !utf8.Valid(raw):
		dec := legacyCodePages[lang]
		if dec == nil {
			dec = charmap.Windows1252
		}
		if out, err := dec.NewDecoder().Bytes(raw); err == nil {
			raw = out
		}
	}
	text := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// utf16Order recognises UTF-16 without a byte order mark: text whose every
// other byte is zero.
func utf16Order(raw []byte) *unicode.Endianness {
	n := min(len(raw)&^1, 512)
	if n < 8 {
		return nil
	}
	even, odd := 0, 0
	for i := 0; i < n; i += 2 {
		if raw[i] == 0 {
			even++
		}
		if raw[i+1] == 0 {
			odd++
		}
	}
	order := unicode.LittleEndian
	switch {
	case odd*10 >= n/2*9 && even == 0:
	case even*10 >= n/2*9 && odd == 0:
		order = unicode.BigEndian
	default:
		return nil
	}
	return &order
}

// mostlyUTF8 reports whether a file that is not valid UTF-8 still has far more
// UTF-8 sequences than broken bytes: a stray byte in a UTF-8 file.
func mostlyUTF8(raw []byte) bool {
	valid, broken := 0, 0
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		switch {
		case r == utf8.RuneError && size == 1:
			broken++
		case size > 1:
			valid++
		}
		raw = raw[size:]
	}
	return valid > 2*broken
}

var (
	srtTimes   = regexp.MustCompile(`(?m)^\s*(\d{1,2}):(\d{2}:\d{2})[,.](\d{3})\s*-->\s*(\d{1,2}):(\d{2}:\d{2})[,.](\d{3}).*$`)
	assTags    = regexp.MustCompile(`\{[^}]*\}`)
	fontTags   = regexp.MustCompile(`(?i)</?font[^>]*>`)
	assDrawing = regexp.MustCompile(`\\p[1-9]`)
)

func convertSubtitle(text, codec, want string) ([]byte, bool) {
	styled := codec == "ass" || codec == "ssa"
	if want == "ass" || want == "ssa" {
		return []byte(text), styled
	}
	vtt := text
	switch {
	case styled:
		vtt = assToVTT(text)
	case codec == "subrip":
		vtt = "WEBVTT\n\n" + srtToVTT(text)
	}
	switch want {
	case "vtt":
		return []byte(vtt), true
	case "srt":
		if codec == "subrip" {
			return []byte(text), true
		}
		return []byte(vttToSRT(vtt)), true
	case "js":
		return subtitleJSON(vtt), true
	}
	return nil, false
}

// srtToVTT rewrites SubRip cues for WebVTT: two-digit hours, a dot before the
// milliseconds, and without the ASS position tags ({\an8}) and font tags many
// SubRip files carry, which WebVTT shows as text.
func srtToVTT(text string) string {
	text = srtTimes.ReplaceAllStringFunc(text, func(line string) string {
		m := srtTimes.FindStringSubmatch(line)
		from, _ := strconv.Atoi(m[1])
		to, _ := strconv.Atoi(m[4])
		return fmt.Sprintf("%02d:%s.%s --> %02d:%s.%s", from, m[2], m[3], to, m[5], m[6])
	})
	return fontTags.ReplaceAllString(assTags.ReplaceAllString(text, ""), "")
}

// assToVTT keeps the text and times of an ASS file.
func assToVTT(text string) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	start, end, line, fields := 1, 2, 9, 10
	stamp := func(v string) string { // 0:01:02.34
		v = strings.TrimSpace(v)
		if len(v) > 1 && v[1] == ':' {
			v = "0" + v
		}
		return v + "0"
	}
	events := false
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			events = strings.EqualFold(l, "[Events]")
			continue
		}
		if !events {
			continue
		}
		if names, ok := strings.CutPrefix(l, "Format:"); ok {
			list := strings.Split(names, ",")
			fields = len(list)
			for i, name := range list {
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "start":
					start = i
				case "end":
					end = i
				case "text":
					line = i
				}
			}
			continue
		}
		event, ok := strings.CutPrefix(l, "Dialogue:")
		if !ok {
			continue
		}
		parts := strings.SplitN(event, ",", fields)
		if len(parts) <= max(start, end, line) {
			continue
		}
		if assDrawing.MatchString(parts[line]) {
			continue // a vector drawing, not text
		}
		words := assTags.ReplaceAllString(parts[line], "")
		words = strings.NewReplacer(`\N`, "\n", `\n`, "\n", `\h`, " ").Replace(words)
		if strings.TrimSpace(words) != "" {
			fmt.Fprintf(&b, "%s --> %s\n%s\n\n", stamp(parts[start]), stamp(parts[end]), words)
		}
	}
	return b.String()
}
