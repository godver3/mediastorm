package mediaresolve

import (
	"regexp"
	"strconv"
	"strings"
)

// seasonWord and countedWord match words whose number is not that of an episode,
// and what separates them from it.
const (
	seasonWord  = `(?i)(?:^|[^\p{L}])(?:seasons?|staffeln?|saisons?|series|temporadas?)[\s._]*`
	countedWord = `(?i)(?:^|[^\p{L}])(?:seasons?|staffeln?|saisons?|series|temporadas?|parts?|pts?|dis[ck]s?|cds?|vol(?:umes?)?)[\s._]*`
)

// episodeRange is what a name such as "S01E01-E03" covers.
type episodeRange struct {
	first, last int
	coded       bool // the numbers follow an E
	padded      bool // the first number has a zero before it
	spaced      bool // "E05 - 06", which may also be a code and the absolute number
	seasons     bool // it goes on into another season
}

var (
	// codedRangePattern matches "E01-E03", "E01E02" and "E01-S01E03".
	codedRangePattern = regexp.MustCompile(`(?i)(?:s(\d{1,2})[\s._]*)?e(\d{1,4})[\s._]*[-–~+&]?[\s._]*(?:s(\d{1,2})[\s._]*)?e(\d{1,4})(?:[^\p{L}\p{N}]|[ev]\d|$)`)
	// plainRangePattern matches two numbers with a dash, "E10-12", "- 01-12" and
	// "01 ~ 12", and what stands around them.
	plainRangePattern = regexp.MustCompile(`(?i)(e|[^\p{L}\p{N}])(\d{1,4})([\s._]*)([-–~])([\s._]*)(\d{1,4})(?:[^\p{L}\p{N}]|$)`)
	// countedWordPattern matches the end of a name before such a number,
	// countedNumberPattern the word and its number.
	countedWordPattern   = regexp.MustCompile(countedWord + `$`)
	countedNumberPattern = regexp.MustCompile(countedWord + `\d{1,4}(?:-\d{1,4})?`)
	// partPattern matches a part, whose number may be that of the episode if there
	// is no better one.
	partPattern = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:parts?|pts?)[\s._]*\d`)
	// seasonNumberPattern matches the season in "Staffel 2" or "Show.S02.1080p".
	seasonNumberPattern = regexp.MustCompile(seasonWord + `(\d{1,2})(?:[^\p{N}]|$)|(?i)(?:^|[^\p{L}\p{N}])s(\d{1,2})(?:[^\p{L}\p{N}]|$)`)
	// numberedFolderPattern matches the folder of an episode, "02 - Title" or "02
	// Title". seasonFolderPattern matches "1. Staffel".
	numberedFolderPattern = regexp.MustCompile(`^[/\\]?\d{1,3}(?:([\s_]*-[\s_]+|\.\s+)|[\s._-]+)\p{L}`)
	seasonFolderPattern   = regexp.MustCompile(`(?i)^[/\\]?\d{1,3}[\s._-]*(?:st|nd|rd|th|ª|º)?[\s._-]*(?:seasons?|staffeln?|saisons?|series|temporadas?|parts?|dis[ck]s?|cds?|vol(?:umes?)?)(?:[^\p{L}]|$)`)
	// afterSpacedRangePattern matches what may follow "05 - 06". In "S02E05 - 10
	// Years" and "05 - 24 Hours" the second number begins a title.
	afterSpacedRangePattern = regexp.MustCompile(`(?i)^\s*(?:$|[\[(]|\d{3,4}[pi](?:[^\p{L}\p{N}]|$)|\.[a-z][a-z0-9]{1,3}$)`)
	// dateAfterDayPattern matches the rest of "05-06-2020" after the second number.
	dateAfterDayPattern = regexp.MustCompile(`^-(?:19|20)\d{2}(?:[^\p{N}]|$)`)
	// dashedCodePattern matches the season and the episode in "Show 1-02".
	dashedCodePattern = regexp.MustCompile(`(?:^|[^\p{L}\p{N}-])(\d)-(\d{1,3})(?:[^\p{L}\p{N}-]|$)`)
	// jointCodePattern matches the double episode "s01e0102".
	jointCodePattern = regexp.MustCompile(`(?i)s\d{1,2}e(\d{2})(\d{2})(?:[^\p{N}]|$)`)
	// episodeWordPattern matches a number that is said to be an episode.
	episodeWordPattern = regexp.MustCompile(`(?i)(?:^|[^\p{L}])ep(?:isode)?[\s._]*(\d{1,4})(?:[^\p{L}\p{N}]|$)`)
)

// parseEpisodeRange reads the episodes that one part of a path covers. Numbers
// that do not rise are none, as in "9-1-1", nor are years, or numbers written
// differently, as the episode and the absolute number in "S02E05 - 017". Beside
// a code, only a range that begins with it counts, not "S01E05 Part 1-2".
func parseEpisodeRange(part string) (episodeRange, bool) {
	if m := codedRangePattern.FindStringSubmatch(part); m != nil {
		return episodeRange{first: atoi(m[2]), last: atoi(m[4]), coded: true, seasons: m[3] != "" && atoi(m[1]) != atoi(m[3])}, true
	}
	hasCode := findEpisodeCode(part) != nil
	for _, at := range plainRangePattern.FindAllStringSubmatchIndex(part, -1) {
		group := func(i int) string { return part[at[2*i]:at[2*i+1]] }
		from, to := group(2), group(6)
		r := episodeRange{first: atoi(from), last: atoi(to), coded: strings.EqualFold(group(1), "e")}
		r.spaced = group(3)+group(5) != "" && group(4) != "~"
		r.padded = strings.HasPrefix(from, "0")
		padded := r.padded || strings.HasPrefix(to, "0")
		switch {
		case r.first >= r.last, padded && len(from) != len(to), hasCode && !r.coded:
		case !r.coded && (r.first >= 1900 && r.last <= 2100 || countedWordPattern.MatchString(part[:at[4]]) || dateAfterDayPattern.MatchString(part[at[13]:])):
		case r.spaced && (len(to) > len(from)+1 || !afterSpacedRangePattern.MatchString(part[at[13]:])):
		default:
			return r, true
		}
	}
	return episodeRange{}, false
}

// parseFileRange reads the episodes that the file of a path holds, if it holds
// several. Its code tells them, or else a folder that names the season and a
// larger range.
func parseFileRange(label string) (code EpisodeCode, last int, ok bool) {
	dir, file := splitFile(label)
	r, ok := parseEpisodeRange(file)
	season, episode, coded := parseEpisodeFromString(file)
	if m := jointCodePattern.FindStringSubmatch(file); m != nil && !ok {
		// "S01E0102" may also be the 102nd episode, the folder has to say.
		for _, part := range pathParts(dir) {
			if around, named := parseEpisodeRange(part); named && around.first == atoi(m[1]) && around.last == atoi(m[2]) {
				r, ok, episode = around, true, around.first
			}
		}
	}
	switch {
	case !ok || r.seasons || r.last <= r.first || r.last-r.first > 3:
		return EpisodeCode{}, 0, false
	case coded:
		// Only in the first season are the absolute numbers those of the episodes.
		if r.first != episode || r.spaced && season != 1 {
			return EpisodeCode{}, 0, false
		}
		return EpisodeCode{Season: season, Episode: r.first}, r.last, true
	case r.coded:
		season, _, coded := parseEpisodeFromString(dir)
		if !coded {
			season = namedSeason(dir)
		}
		return EpisodeCode{Season: season, Episode: r.first}, r.last, !r.spaced // "E05-06"
	case r.spaced || r.first < 10 && !r.padded:
		return EpisodeCode{}, 0, false // "Ben 10 - 12" and "Show 1-4", the first number is something else
	}
	for _, part := range pathParts(dir) {
		around, named := parseEpisodeRange(part)
		if season, _, coded := parseEpisodeFromString(part); named && coded && around.first <= r.first && r.last <= around.last {
			return EpisodeCode{Season: season, Episode: r.first}, r.last, true
		}
	}
	return EpisodeCode{}, 0, false
}

// namedSeason returns the season that a name gives on its own, or else the first.
func namedSeason(name string) int {
	all := seasonNumberPattern.FindAllStringSubmatch(name, -1)
	if len(all) == 0 {
		return 1
	}
	last := all[len(all)-1]
	return atoi(last[1] + last[2])
}

// isEpisodeFolder reports whether the last folder of a path is that of an
// episode. The outermost one is that of the release, as in "13 Reasons Why".
func isEpisodeFolder(folders []string) bool {
	if len(folders) == 0 {
		return false
	}
	folder := folders[len(folders)-1]
	if _, isRange := parseEpisodeRange(folder); isRange || seasonFolderPattern.MatchString(folder) {
		return false
	}
	if _, ok := parseClearEpisodeNumber(folder + " "); ok {
		return true
	}
	m := numberedFolderPattern.FindStringSubmatch(folder)
	return m != nil && (m[1] != "" || len(folders) > 1)
}

// fileCovers reports whether the file of a path holds several episodes and
// target is one of them.
func fileCovers(label string, target EpisodeCode) bool {
	first, last, ok := parseFileRange(label)
	return ok && target.Season == first.Season && target.Episode >= first.Episode && target.Episode <= last
}

// parseDashedCode reads the season and the episode of a name such as "Show
// 1-02". It is not clear in "Show 1-2", which may also hold two episodes. rest
// is the name without them.
func parseDashedCode(name string) (code EpisodeCode, clear bool, rest string, ok bool) {
	at := dashedCodePattern.FindStringSubmatchIndex(name)
	if at == nil || countedWordPattern.MatchString(name[:at[2]]) {
		return EpisodeCode{}, false, name, false
	}
	code = EpisodeCode{Season: atoi(name[at[2]:at[3]]), Episode: atoi(name[at[4]:at[5]])}
	return code, at[5]-at[4] > 1, name[:at[2]] + " " + name[at[5]:], code.Season > 0 && code.Episode > 0
}

// parseClearEpisodeNumber reads a number that is an episode for sure.
func parseClearEpisodeNumber(part string) (int, bool) {
	if episode, ok := ParseAbsoluteEpisodeNumber(part); ok {
		return episode, true
	}
	if m := episodeWordPattern.FindStringSubmatch(part); m != nil {
		return atoi(m[1]), true
	}
	return 0, false
}

// atoi converts the digits that a pattern has matched.
func atoi(digits string) int {
	n, _ := strconv.Atoi(digits)
	return n
}
