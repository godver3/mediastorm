package localmedia

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSubtitleFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"Film.mkv", "Film.srt", "Film.de.srt", "film.EN.forced.ass", "Film.english.sdh.srt", "Film.pt-BR.vtt", "Film.ger.Commentary.srt",
		"Film.fre.srt", "Film.sub.srt", "Film.dub.de.srt", "Film.zh-Hant.srt",
		"Film 2.srt", "Film.nfo", "Other.de.srt", "Film.sup",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	elsewhere := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(elsewhere, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := os.Symlink(elsewhere, filepath.Join(dir, "Film.it.srt")) == nil
	if err := os.Mkdir(filepath.Join(dir, "Film.es.srt"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := map[string]SubtitleFile{}
	for _, f := range subtitleFiles(filepath.Join(dir, "Film.mkv")) {
		f.Path = ""
		got[f.Name] = f
	}
	want := []SubtitleFile{
		{Name: "Film.srt", Codec: "subrip"},
		{Name: "Film.de.srt", Codec: "subrip", Language: "deu"},
		{Name: "film.EN.forced.ass", Codec: "ass", Language: "eng", Forced: true},
		{Name: "Film.english.sdh.srt", Codec: "subrip", Language: "eng", SDH: true},
		{Name: "Film.pt-BR.vtt", Codec: "webvtt", Language: "por", Title: "pt-BR"},
		{Name: "Film.ger.Commentary.srt", Codec: "subrip", Language: "deu", Title: "Commentary"},
		{Name: "Film.fre.srt", Codec: "subrip", Language: "fra"},
		{Name: "Film.sub.srt", Codec: "subrip", Title: "sub"},
		{Name: "Film.dub.de.srt", Codec: "subrip", Language: "deu", Title: "dub"},
		{Name: "Film.zh-Hant.srt", Codec: "subrip", Language: "zho", Title: "zh-Hant"},
	}
	if linked {
		want = append(want, SubtitleFile{Name: "Film.it.srt", Codec: "subrip", Language: "ita"})
	}
	for _, w := range want {
		if got[w.Name] != w {
			t.Errorf("%s: got %+v, want %+v", w.Name, got[w.Name], w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("found %d files, want %d: %v", len(got), len(want), got)
	}
}
