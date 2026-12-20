package localmedia

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// SubtitleFile is a text subtitle lying next to a video: "Film.mkv" has
// "Film.srt", "Film.de.srt" or "Film.en.forced.ass".
type SubtitleFile struct {
	Path     string
	Name     string
	Codec    string // subrip, ass, ssa or webvtt
	Language string // ISO 639-2/T ("deu"), "" when the name does not say
	Title    string // what else the name says (a region or script it gives, too)
	Forced   bool
	SDH      bool
}

var subtitleCodecs = map[string]string{".srt": "subrip", ".ass": "ass", ".ssa": "ssa", ".vtt": "webvtt"}

// SubtitleFiles lists the subtitle files of the local item a stream path
// names, in a stable order.
func (s *Service) SubtitleFiles(ctx context.Context, streamPath string) []SubtitleFile {
	id, ok := ParseStreamPath(streamPath)
	if !ok {
		return nil
	}
	item, err := s.GetItem(ctx, id)
	if err != nil {
		return nil
	}
	return subtitleFiles(item.FilePath)
}

func subtitleFiles(video string) []SubtitleFile {
	dir := filepath.Dir(video)
	entries, err := os.ReadDir(dir) // sorted by name
	if err != nil {
		return nil
	}
	base := filepath.Base(video)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	var out []SubtitleFile
	for _, e := range entries {
		name := e.Name()
		ext := filepath.Ext(name)
		codec := subtitleCodecs[strings.ToLower(ext)]
		stem := strings.TrimSuffix(name, ext)
		if codec == "" || len(stem) < len(base) || !strings.EqualFold(stem[:len(base)], base) || !regularFile(dir, e) {
			continue
		}
		rest := stem[len(base):]
		if rest != "" && rest[0] != '.' { // "Film 2.srt" is not Film's
			continue
		}
		f := SubtitleFile{Path: filepath.Join(dir, name), Name: name, Codec: codec}
		var title []string
		for _, part := range strings.Split(strings.TrimPrefix(rest, "."), ".") {
			word := strings.ToLower(strings.TrimSpace(part))
			switch lang, variant := subtitleLanguage(word); {
			case word == "":
			case word == "forced" || word == "foreign":
				f.Forced = true
			case word == "sdh" || word == "cc" || word == "hi" && f.Language != "":
				f.SDH = true
			case word == "default":
			case f.Language == "" && lang != "":
				f.Language = lang
				if variant {
					title = append(title, strings.TrimSpace(part)) // pt-BR, zh-Hant
				}
			default:
				title = append(title, strings.TrimSpace(part))
			}
		}
		f.Title = strings.Join(title, " ")
		out = append(out, f)
	}
	return out
}

// regularFile reports whether a directory entry is a regular file, following
// a symbolic link as the library scan does for videos.
func regularFile(dir string, e os.DirEntry) bool {
	if e.Type().IsRegular() {
		return true
	}
	if e.Type()&os.ModeSymlink == 0 {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, e.Name()))
	return err == nil && info.Mode().IsRegular()
}

// subtitleLanguage reads a language code ("de", "ger", "deu", "pt-BR") or an
// English name ("german"). Codes are taken only for languages with a two-letter
// code, so words such as "sub" or "dub" are no language. variant reports a
// region or script the word gives as well.
func subtitleLanguage(word string) (lang string, variant bool) {
	code, rest, _ := strings.Cut(word, "-")
	if n := len(code); n == 2 || n == 3 {
		if tag, err := language.Parse(code); err == nil && len(baseOf(tag)) == 2 {
			base, _ := tag.Base()
			if rest == "" {
				return base.ISO3(), false
			}
			if _, err := language.Parse(word); err == nil {
				return base.ISO3(), true
			}
		}
	}
	i := slices.IndexFunc(display.Supported.Tags(), func(t language.Tag) bool {
		_, script, region := t.Raw()
		return script.String() == "Zzzz" && region.String() == "ZZ" && strings.EqualFold(display.English.Languages().Name(t), word)
	})
	if i < 0 {
		return "", false
	}
	base, _ := display.Supported.Tags()[i].Base()
	return base.ISO3(), false
}

// baseOf is a tag's language, canonical ("ger" reads as "de").
func baseOf(tag language.Tag) string {
	base, confidence := tag.Base()
	if confidence == language.No {
		return ""
	}
	return base.String()
}
