package plexbridge

import (
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// lang is a language as Plex describes it on a stream.
type lang struct{ name, tag, code string }

// language reads the codes files carry (deu, ger, de, pt-BR).
func languageOf(code string) lang {
	code = strings.TrimSpace(code)
	tag, err := language.Parse(code)
	base, conf := tag.Base()
	if code == "" || err != nil || conf == language.No || base.String() == "und" {
		return lang{name: "Unknown"}
	}
	return lang{name: display.Self.Name(tag), tag: base.String(), code: base.ISO3()}
}
