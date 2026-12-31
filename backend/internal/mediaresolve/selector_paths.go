package mediaresolve

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// extraPattern matches the names of files that come with an episode.
var extraPattern = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(making[\s._-]*of|behind[\s._-]*the[\s._-]*scenes|deleted[\s._-]*scenes?|gag[\s._-]*reel|bloopers?|interviews?|previews?|recap|creditless|nc[\s._-]*(?:op|ed))(?:[^\p{L}]|$)`)

// matchingCandidates returns the candidates that are the target episode. names
// reports whether a label names it in its innermost part that has an episode,
// or else in a folder around that, and covers whether its file holds several
// episodes and the target is one of them.
func matchingCandidates(candidates []Candidate, names func(label string) (own, folder bool), covers func(label string) bool) []int {
	var matching, byRange, byFolder []int
	numbered := map[string]bool{} // folders named like the target whose file has another number
	for idx, cand := range candidates {
		own, folder := names(cand.Label)
		fmt.Printf("[selector]   Candidate[%d]: %q - matches=%v folderMatches=%v\n", idx, cand.Label, own, folder)
		if own {
			matching = append(matching, idx)
		} else if covers(cand.Label) {
			byRange = append(byRange, idx)
		} else if folder && !IsNonContentCandidate(cand.Label) {
			byFolder = append(byFolder, idx)
			dir, _ := splitFile(cand.Label)
			numbered[dir] = true
		}
	}
	// Beside such a file, an extra of the release is not the episode.
	matching = slices.DeleteFunc(matching, func(idx int) bool {
		dir, file := splitFile(candidates[idx].Label)
		return numbered[dir] && fileEpisode(file) == "" && (isExtra(dir, file) || IsNonContentCandidate(file))
	})
	if len(matching) > 0 {
		return matching
	}
	if len(byRange) > 0 {
		return byRange
	}
	// The release is the episode, its file is numbered differently. Files with
	// several numbers are other episodes.
	episodes := map[string]bool{}
	for _, idx := range byFolder {
		_, file := splitFile(candidates[idx].Label)
		episodes[fileEpisode(file)] = true
	}
	if len(episodes) == 1 {
		return byFolder
	}
	return nil
}

// isExtra reports whether the name of a file says that it comes with an
// episode. Words that its folder has too belong to the title.
func isExtra(dir, file string) bool {
	word := extraPattern.FindStringSubmatch(file)
	return word != nil && !strings.Contains(strings.ToLower(dir), strings.ToLower(word[1]))
}

// fileEpisode is EpisodeLabel for the name of a file, which may also be a plain
// number such as "01.mkv".
func fileEpisode(file string) string {
	label := EpisodeLabel(file)
	if label == "" {
		if episode, ok := parseEpisodeNumber(file); ok {
			label = fmt.Sprintf("e%d", episode)
		}
	}
	return label
}

// splitFile splits the last part off a path.
func splitFile(label string) (dir, file string) {
	parts := pathParts(label)
	file = parts[len(parts)-1]
	return label[:len(label)-len(file)], file
}

// innerNumber reads a plain episode number with find, but only inside the
// innermost part of a path that has a code. That one and the folders around it
// may have any number, as in "Babylon 5/Babylon 5 S01E02.mkv".
func innerNumber(find func(string) (int, bool)) func(string) (int, bool) {
	coded := false
	return func(part string) (int, bool) {
		if coded = coded || findEpisodeCode(part) != nil; coded {
			return 0, false
		}
		return find(part)
	}
}

// plainNumber checks the plain episode number that find reads from a part of a
// path. A range is not its last episode. Some numbers in the name of a file only
// count if it has no better one: "Show 1-02" is the second episode of the first
// season, and in "02 - Title/Show 1-2.mkv" and "04 - Title/Title Part 1.mkv" the
// folder tells the episode.
func plainNumber(label string, find func(string) (int, bool)) func(string) (int, bool) {
	parts := pathParts(label)
	file := parts[len(parts)-1]
	inFolder := isEpisodeFolder(parts[:len(parts)-1])
	code, clear, rest, dashed := parseDashedCode(file)
	return func(part string) (int, bool) {
		episode, ok := find(part)
		if !ok {
			return 0, false
		}
		if r, isRange := parseEpisodeRange(part); isRange && episode == r.last && (part != file || !r.spaced && !(len(parts) > 1 && clear && code.Season == 1)) {
			return 0, false
		}
		if part != file || len(parts) == 1 {
			return episode, true
		}
		if at := countedNumberPattern.FindStringIndex(file); at != nil {
			if m := episodeWordPattern.FindStringSubmatch(file); m != nil {
				return atoi(m[1]), true // "Season 1 Episode 03"
			}
			before := file[:at[0]] + " "
			if first, ok := parseClearEpisodeNumber(before); ok {
				return first, true // "Show E04 Part 1"
			}
			if first, ok := parseEpisodeNumber(before); ok {
				return first, true // "04 - The End Part 1"
			}
			better, ok := parseEpisodeNumber(countedNumberPattern.ReplaceAllString(file, " "))
			switch {
			case ok && namedSeason(file) != 1:
				return 0, false // "Staffel 2 - 02"
			case ok && better == episode:
			case inFolder:
				return 0, false
			case !ok || partPattern.MatchString(file):
				return episode, true
			default:
				return better, true // "Staffel 1 - 02"
			}
		}
		if _, better := parseEpisodeNumber(rest); !dashed || better || episode != code.Season && episode != code.Episode {
			return episode, true
		}
		switch {
		case clear && code.Season == 1:
			return code.Episode, true
		case clear && code.Episode < 10:
			return 0, false // of another season, plain numbers are only asked for in the first
		}
		return episode, !inFolder
	}
}

// numberBesideCode keeps find, which reads a plain episode number, from taking
// one out of a range such as "S01E10-12" if a part of label has a code: that
// part, or the range itself, then tells the episode.
func numberBesideCode(label string, find func(string) (int, bool)) func(string) (int, bool) {
	if len(pathParts(label)) == 1 || findEpisodeCode(label) == nil {
		return find
	}
	_, file := splitFile(label)
	return func(part string) (int, bool) {
		_, ok := parseEpisodeRange(part)
		if part == file && ok {
			_, _, ok = parseFileRange(label)
		}
		if ok {
			return 0, false
		}
		return find(part)
	}
}

// pathNames reads an episode from every part of a path with find, the last part
// first. own is whether the first one found is target, folder whether a part
// further out is that does not name a range of episodes. A range only counts for
// files without any number: it does not say which of them is which.
func pathNames[T comparable](label string, target T, find func(part string) (T, bool)) (own, folder bool) {
	parts := pathParts(label)
	known, numbered := false, false
	for i := len(parts) - 1; i >= 0; i-- {
		part := parts[i]
		_, isRange := parseEpisodeRange(part)
		if isRange && numbered {
			known = true
		}
		numbered = numbered || fileEpisode(part) != ""
		if i < len(parts)-1 && endsInEpisodePattern.MatchString(part) {
			part += " " // some patterns want something after the number
		}
		found, ok := find(part)
		switch {
		case !ok:
		case !known && found == target:
			return true, false
		case found == target && !isRange:
			return false, true
		default:
			known = true
		}
	}
	return false, false
}

// pathParts splits a path into its folders and the file. Each part keeps the
// separator before it. A title may have slashes too, but between spaces or
// within brackets, as in "[HEVC/10-bit]". The latter become a "+", so that they
// do not set off a number.
func pathParts(value string) []string {
	if strings.Contains(value, " / ") {
		return []string{value}
	}
	value = bracketedSlashPattern.ReplaceAllString(value, "$1+$2")
	var parts []string
	start := 0
	for i := 1; i < len(value); i++ {
		if value[i] == '/' || value[i] == '\\' {
			parts = append(parts, value[start:i])
			start = i
		}
	}
	return append(parts, value[start:])
}
