package mediaresolve

import (
	"encoding/json"
	"slices"
)

// ReadEpisodeAliases accepts only the explicit coordinates bound by filtering.
func ReadEpisodeAliases(value string) []EpisodeCode {
	var aliases []EpisodeCode
	if len(value) > 4096 || json.Unmarshal([]byte(value), &aliases) != nil || len(aliases) > 8 {
		return nil
	}
	for _, a := range aliases {
		if a.Season < 1 || a.Episode < 1 {
			return nil
		}
	}
	return aliases
}

// CandidateMatchesEpisodeAlias requires an explicit code. Bare E01 filenames
// cannot establish which numbering system a multi-season pack uses.
func CandidateMatchesEpisodeAlias(label string, aliases []EpisodeCode) bool {
	own, folder := labelNamesAlias(label, aliases)
	return own || folder || aliasCovers(label, aliases)
}

func aliasCovers(label string, aliases []EpisodeCode) bool {
	return slices.ContainsFunc(aliases, func(a EpisodeCode) bool { return fileCovers(label, a) })
}

func labelNamesAlias(label string, aliases []EpisodeCode) (own, folder bool) {
	for _, a := range aliases {
		aliasOwn, aliasFolder := labelHasCode(label, a)
		own, folder = own || aliasOwn, folder || aliasFolder
	}
	return own, folder && !own
}

// XEM absolute numbers can restart each season (Kaiju S02E01 has scene
// absolute 1, TVDB absolute 13). Never use that 1 to accept an explicit S01E001.
func CandidateMatchesSelectionAbsolute(label string, hints SelectionHints) bool {
	if hints.MappedSeason {
		if code, ok := ExtractEpisodeCode(label); ok && code.Season != hints.TargetSeason {
			return false
		}
	}
	return CandidateMatchesAbsoluteEpisode(label, hints.AbsoluteEpisodeNumber)
}
