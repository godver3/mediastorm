package jellyfinbridge

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/services/localmedia"
)

func TestConvertSubtitleFiles(t *testing.T) {
	srt := "1\n0:00:01,500 --> 00:00:02,000 X1:0\n{\\an8}<font color=\"#ffff00\">Grüße</font>\n\n"
	ass := "[Script Info]\nTitle: x\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:01.50,0:00:02.00,Default,,0,0,0,,{\\i1}One, two{\\i0}\\Nthree\n" +
		"Dialogue: 0,0:00:03.00,0:00:04.00,Default,,0,0,0,,{\\p1}m 0 0 l 100 0 100 100{\\p0}\n"
	for _, c := range []struct{ text, codec, want, contains string }{
		{srt, "subrip", "srt", "0:00:01,500 --> 00:00:02,000 X1:0\n{\\an8}"},
		{srt, "subrip", "vtt", "WEBVTT\n\n1\n00:00:01.500 --> 00:00:02.000\nGrüße\n"},
		{srt, "subrip", "js", "Grüße"},
		{ass, "ass", "ass", "{\\i1}"},
		{ass, "ass", "vtt", "00:00:01.500 --> 00:00:02.000\nOne, two\nthree"},
		{ass, "ass", "srt", "00:00:01,500 --> 00:00:02,000\nOne, two\nthree"},
	} {
		got, ok := convertSubtitle(c.text, c.codec, c.want)
		if !ok || !strings.Contains(string(got), c.contains) {
			t.Errorf("%s as %s: got %q, want it to contain %q", c.codec, c.want, got, c.contains)
		}
	}
	if _, ok := convertSubtitle(srt, "subrip", "ass"); ok {
		t.Error("a SubRip file has no ASS form")
	}
	if got, _ := convertSubtitle(ass, "ass", "vtt"); strings.Contains(string(got), "m 0 0") {
		t.Errorf("an ASS drawing became a cue: %q", got)
	}
}

func TestSubtitleFileEncodings(t *testing.T) {
	cyrillic, _ := charmap.Windows1251.NewEncoder().String("Привет\r\n")
	for _, c := range []struct {
		name, raw, lang, want string
	}{
		{"Windows-1252", "Gr\xfc\xdfe\r\n", "deu", "Grüße\n"},
		{"Windows-1252 without a language", "Gr\xfc\xdfe", "", "Grüße"},
		{"Windows-1251 for Russian", cyrillic, "rus", "Привет\n"},
		{"UTF-16 with its mark", "\xff\xfea\x00\xfc\x00", "", "aü"},
		{"UTF-16 without a mark", "H\x00a\x00l\x00l\x00o\x00 \x00W\x00e\x00l\x00t\x00", "", "Hallo Welt"},
		{"UTF-8 with a stray byte", "Grüße, schöne Öfen \xe9", "deu", "Grüße, schöne Öfen \uFFFD"},
		{"UTF-8 with its mark", "\xef\xbb\xbfGrüße", "", "Grüße"},
	} {
		if got := subtitleText([]byte(c.raw), c.lang); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Subtitle files are listed after the file's own streams; ASS goes out as
// ASS only to clients that take it, others get WebVTT, as for embedded
// tracks. Languages are the codes of Jellyfin's culture list.
func TestSubtitleFilesInTheMediaSource(t *testing.T) {
	s := &Server{}
	s.deps.SubtitleFiles = func(context.Context, string) []localmedia.SubtitleFile {
		return []localmedia.SubtitleFile{
			{Name: "Film.de.ass", Codec: "ass", Language: "deu"},
			{Name: "Film.fr.srt", Codec: "subrip", Language: "fra", Forced: true},
		}
	}
	p := &principal{Session: models.Session{Token: "tok"}}
	assProfile := json.RawMessage(`{"SubtitleProfiles":[{"Format":"ass","Method":"External"}]}`)
	for _, c := range []struct {
		name    string
		profile json.RawMessage
		codec   string
		ext     string
	}{
		{"takes ASS", assProfile, "ass", ".ass?"},
		{"takes no ASS", nil, "webvtt", ".vtt?"},
	} {
		sess := &playSession{ID: "ps", ItemID: "item", MediaSourceID: "ms"}
		source := dto.MediaSourceInfo{MediaStreams: []dto.MediaStream{{Type: "Video", Index: 0}, {Type: "Subtitle", Index: 3}}}
		s.addSubtitleFiles(httptest.NewRequest("GET", "/", nil), p, sess, "/local/x", c.profile, &source)
		if len(source.MediaStreams) != 4 {
			t.Fatalf("%s: streams = %+v", c.name, source.MediaStreams)
		}
		ass, srt := source.MediaStreams[2], source.MediaStreams[3]
		if ass.Index != 4 || srt.Index != 5 || ass.Codec != c.codec || !strings.Contains(ass.DeliveryURL, "/Subtitles/4/0/Stream"+c.ext) {
			t.Errorf("%s: ASS file = %+v", c.name, ass)
		}
		if ass.Language != "deu" || srt.Language != "fra" || !srt.IsForced || !strings.Contains(srt.DeliveryURL, ".vtt?") || !srt.IsExternal {
			t.Errorf("%s: languages %q, %q; SubRip file = %+v", c.name, ass.Language, srt.Language, srt)
		}
		if sess.subtitleFiles[4].Name != "Film.de.ass" || sess.subtitleFiles[5].Name != "Film.fr.srt" {
			t.Errorf("%s: session files = %+v", c.name, sess.subtitleFiles)
		}
	}
}
