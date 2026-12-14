package filter

import (
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"novastream/utils/similarity"
)

func stripFlattenedAnimeReleaseGroupPrefix(title string) string {
	normalized := normalizeForContainment(title)
	for _, prefix := range flattenedAnimeReleaseGroupPrefixes {
		if remainder, ok := strings.CutPrefix(normalized, prefix+" "); ok {
			return strings.TrimSpace(remainder)
		}
	}
	return ""
}

func parseFormulaOneEvents(title string) (int, []int, bool) {
	xYear, xNumber, xRaw, hasX := parseFormulaOneEventPattern(formulaOneXPattern, title)
	roundYear, roundNumber, _, hasRound := parseFormulaOneEventPattern(formulaOneRoundPattern, title)

	if hasX {
		// Torrentio uses both "2026x14 R01" (TVDB episode 14, round 1)
		// and "2026x004 R01" (release sequence 004, round 1). Treat
		// three-digit x values as sequence numbers when a round is present.
		if len(xRaw) <= 2 || !hasRound || roundYear != xYear {
			return xYear, []int{xNumber}, true
		}
		return roundYear, []int{roundNumber}, true
	}

	if hasRound {
		return roundYear, []int{roundNumber}, true
	}

	return 0, nil, false
}

func parseFormulaOneEventPattern(pattern *regexp.Regexp, title string) (int, int, string, bool) {
	matches := pattern.FindStringSubmatch(title)
	if len(matches) != 3 {
		return 0, 0, "", false
	}
	year, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0, 0, "", false
	}
	eventNumber, err := strconv.Atoi(matches[2])
	if err != nil {
		return 0, 0, "", false
	}
	return year, eventNumber, matches[2], true
}

func intSliceContains(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func normalizeFormulaOneTitle(title string) string {
	normalized := normalizeForContainment(title)
	fields := strings.Fields(normalized)
	for len(fields) > 0 {
		if _, err := strconv.Atoi(fields[0]); err == nil {
			fields = fields[1:]
			continue
		}
		break
	}
	if len(fields) == 1 && fields[0] == "f1" {
		return "f1"
	}
	if len(fields) == 1 && fields[0] == "formula1" {
		return "formula 1"
	}
	if len(fields) == 2 && fields[0] == "formula" && fields[1] == "1" {
		return "formula 1"
	}
	return normalized
}

func formulaOneTitleIdentity(normalizedTitle string) string {
	fields := strings.Fields(normalizedTitle)
	for i, field := range fields {
		if field == "f1" {
			return "f1"
		}
		if field == "formula1" {
			return "formula 1"
		}
		if field == "formula" && i+1 < len(fields) && fields[i+1] == "1" {
			return "formula 1"
		}
	}
	return ""
}

func formulaOneEventTerms(title string) []string {
	normalized := normalizeForContainment(title)
	if formulaOneTitleIdentity(normalized) == "" {
		return nil
	}
	terms := []string{}
	add := func(term string) {
		if strings.Contains(normalized, term) {
			terms = append(terms, term)
		}
	}
	add("bahrain")
	add("barcelona")
	add("pre season")
	add("testing")
	add("shakedown")
	add("qualifying")
	add("sprint")
	add("race")
	return terms
}

func formulaOneEventTermsMatch(title string, expectedTerms []string) bool {
	normalized := normalizeForContainment(title)
	for _, term := range expectedTerms {
		if !strings.Contains(normalized, term) {
			return false
		}
	}
	return true
}

// normalizeForContainment normalizes a title for containment comparison.
// Converts to lowercase, replaces separators with spaces, and collapses whitespace.
func normalizeApostropheAsSpace(s string) string {
	return normalizeForContainment(strings.NewReplacer("'", " ", "’", " ", "‘", " ", "ʼ", " ", "`", " ").Replace(html.UnescapeString(s)))
}

func normalizeForContainment(s string) string {
	s = html.UnescapeString(s)
	s = strings.ToLower(s)
	s = strings.NewReplacer(
		"'", "",
		"`", "",
		"’", "",
		"‘", "",
		"ʼ", "",
	).Replace(s)
	// Replace common separators with spaces
	s = strings.ReplaceAll(s, ".", " ")
	s = strings.ReplaceAll(s, "-", " ")
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.ReplaceAll(s, ":", " ")
	s = strings.ReplaceAll(s, "(", " ")
	s = strings.ReplaceAll(s, ")", " ")
	s = strings.ReplaceAll(s, "[", " ")
	s = strings.ReplaceAll(s, "]", " ")
	s = strings.ReplaceAll(s, "{", " ")
	s = strings.ReplaceAll(s, "}", " ")
	// Strip diacritical marks (é→e, ü→u, etc.)
	s = stripDiacritics(s)
	// Collapse multiple spaces and trim
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

// stripDiacritics removes combining marks from a string after NFD decomposition,
// converting accented characters to their base form (e.g., "réseau" → "reseau").
func stripDiacritics(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// titleContainmentScore returns a similarity score based on containment between
// a parsed result title (title1) and a candidate/expected title (title2).
//
// Direction matters to avoid false positives from spinoff shows:
//   - candidate contains parsed (result is subset of expected): always valid
//     e.g., expected "The Matrix Reloaded" contains result "Matrix Reloaded"
//   - parsed contains candidate (result has MORE words than expected): only valid
//     if the candidate appears at the START of the parsed title (prefix match)
//     e.g., expected "F1" at start of result "F1 The Movie" → OK
//     e.g., expected "The First 48" NOT at start of "After the First 48" → rejected
func titleContainmentScore(parsedTitle, candidate string) float64 {
	// Require minimum length to avoid matching single characters
	if len(candidate) < 2 || len(parsedTitle) < 2 {
		return 0
	}

	// Case 1: candidate (expected) is longer or equal and contains the parsed title.
	// This means the result is a subset of the expected title. Only treat it as a
	// high-confidence match when the subset is substantial; otherwise a generic
	// trailing word can match a different show (e.g. "Ragnarok" vs "Record of Ragnarok").
	if len(candidate) >= len(parsedTitle) && strings.Contains(candidate, parsedTitle) {
		return candidateContainsParsedScore(candidate, parsedTitle)
	}

	// Case 2: parsed title (result) is longer and contains the candidate
	// Only valid if the candidate appears at the START (prefix match)
	// This prevents "After the First 48" from matching "The First 48"
	// but allows "F1 The Movie" to match "F1"
	if len(parsedTitle) > len(candidate) && strings.HasPrefix(parsedTitle, candidate) {
		// Verify word boundary at end of prefix
		endIdx := len(candidate)
		if endIdx == len(parsedTitle) || parsedTitle[endIdx] == ' ' {
			candidateWords := strings.Fields(candidate)
			parsedWords := strings.Fields(parsedTitle)
			if len(candidateWords) == 1 && len(parsedWords) > 1 && !containsDigit(candidateWords[0]) {
				return 0
			}
			ratio := float64(len(candidate)) / float64(len(parsedTitle))
			if len(candidate) <= 3 && ratio < 0.2 {
				return 0.92
			}
			return 0.90 + (ratio * 0.10)
		}
	}

	return 0
}

func isSeriesPrefixExtensionMismatch(parsedTitle, matchedTitle string, allowAnimeSeasonSubtitle bool) bool {
	parsed := normalizeForContainment(parsedTitle)
	expected := normalizeForContainment(matchedTitle)
	if parsed == "" || expected == "" || parsed == expected {
		return false
	}
	if !strings.HasPrefix(parsed, expected) {
		return false
	}
	endIdx := len(expected)
	if endIdx >= len(parsed) || parsed[endIdx] != ' ' {
		return false
	}
	if formulaOneTitleIdentity(expected) != "" {
		return false
	}
	extraWords := strings.Fields(strings.TrimSpace(parsed[endIdx:]))
	if allowAnimeSeasonSubtitle {
		// Anime releases commonly append a multi-word season title while keeping
		// the base series title (for example, "Dr Stone New World"). Preserve
		// that established matching behavior, but continue rejecting ambiguous
		// one-word extensions such as a distinct sequel or spinoff name.
		return len(extraWords) == 1
	}
	// For ordinary series, an unmatched suffix of any length can identify a
	// separate show. The release year is frequently omitted, so title identity
	// must reject these before a same-numbered episode can be selected.
	return len(extraWords) > 0
}

// trailingAbsoluteEpisode recovers anime release names that ptt-go leaves in
// the parsed title, for example "Kidou Senkan Nadesico-01". The suffix must be
// the only content after the matched title so years and arbitrary title text
// are not reinterpreted as episodes.
func trailingAbsoluteEpisode(parsedTitle, matchedTitle string) (int, bool) {
	parsed := normalizeForContainment(parsedTitle)
	expected := normalizeForContainment(matchedTitle)
	if parsed == "" || expected == "" || !strings.HasPrefix(parsed, expected) {
		return 0, false
	}
	remainder := strings.TrimSpace(strings.TrimPrefix(parsed, expected))
	if !absoluteSuffixPattern.MatchString(remainder) {
		return 0, false
	}
	episode, err := strconv.Atoi(remainder)
	if err != nil || episode <= 0 {
		return 0, false
	}
	return episode, true
}

// hasEpisodeSideContentMarker identifies release suffixes that describe
// ancillary anime content rather than a regular numbered episode. It is only
// used for normal seasons; season-zero searches may legitimately target OVAs.
func hasEpisodeSideContentMarker(rawTitle, matchedTitle string) bool {
	suffix, ok := normalizedTitleSuffix(rawTitle, matchedTitle)
	if !ok || suffix == "" {
		return false
	}
	fields := strings.Fields(suffix)
	tokens := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		tokens[field] = struct{}{}
	}
	has := func(token string) bool {
		_, found := tokens[token]
		return found
	}

	for _, marker := range []string{"movie", "film", "ova", "oav", "trailer", "soundtrack", "ost", "ncop", "nced", "creditless"} {
		if has(marker) {
			return true
		}
	}
	return strings.Contains(" "+suffix+" ", " motion picture ") ||
		strings.Contains(" "+suffix+" ", " music cd ") ||
		(has("op") && has("ed"))
}

func normalizedTitleSuffix(rawTitle, matchedTitle string) (string, bool) {
	raw := normalizeForContainment(rawTitle)
	expected := normalizeForContainment(matchedTitle)
	if raw == "" || expected == "" {
		return "", false
	}
	start := strings.Index(raw, expected)
	if start < 0 {
		return "", false
	}
	if start > 0 && raw[start-1] != ' ' {
		return "", false
	}
	end := start + len(expected)
	if end < len(raw) && raw[end] != ' ' {
		return "", false
	}
	return strings.TrimSpace(raw[end:]), true
}

// isPlausibleEpisodeLessPack keeps exact-title releases and explicitly marked
// batches. Those frequently contain the requested episode even when the
// indexer title has no episode range. Title extensions without a pack marker
// are too ambiguous and commonly represent sequels, movies, or OVAs.
func isPlausibleEpisodeLessPack(rawTitle, parsedTitle, matchedTitle string) bool {
	if normalizeForContainment(parsedTitle) == normalizeForContainment(matchedTitle) {
		return true
	}
	normalizedRaw := normalizeForContainment(rawTitle)
	for _, field := range strings.Fields(normalizedRaw) {
		if field == "batch" || field == "complete" {
			return true
		}
	}
	return false
}

func isStrongTitleIdentity(parsedTitle, matchedTitle string, titleSimilarity float64) bool {
	parsed := normalizeForContainment(parsedTitle)
	expected := normalizeForContainment(matchedTitle)
	if parsed == "" || expected == "" {
		return false
	}
	if parsed == expected {
		return true
	}
	if stripLeadingTitleArticle(parsed) == stripLeadingTitleArticle(expected) {
		return true
	}
	// Release names turn an elided apostrophe into a separator
	// ("Harry.Potter.a.l.ecole.des.sorciers" for "à l'école"), while
	// normalizeForContainment deletes it ("lecole"). Compare with the
	// apostrophe read as a space too.
	if p, e := normalizeApostropheAsSpace(parsedTitle), normalizeApostropheAsSpace(matchedTitle); p != "" &&
		stripLeadingTitleArticle(p) == stripLeadingTitleArticle(e) {
		return true
	}
	// Catalog names such as "Treasure Island (2026)" carry a disambiguating
	// year that release parsers strip from the release title. The year itself
	// is verified separately, so compare the names without it. Only the catalog
	// side is stripped: a year in the release title ("Godzilla 2000",
	// "Blade Runner 2049") is part of that release's name.
	if e := stripTrailingTitleYear(expected); e != "" && e != expected &&
		stripLeadingTitleArticle(parsed) == stripLeadingTitleArticle(e) {
		return true
	}
	if formulaOneTitleIdentity(parsed) != "" && formulaOneTitleIdentity(parsed) == formulaOneTitleIdentity(expected) {
		return true
	}
	if hasInsertedSequelNumber(parsed, expected) {
		return true
	}
	return titleSimilarity >= 0.99
}

// hasInsertedSequelNumber reports whether parsed is expected with a sequel
// number inserted inside it, as release names of film series do
// ("Harry Potter 5 und der Orden des Phoenix" for "Harry Potter und der
// Orden des Phoenix"). A trailing number ("Rocky 2") names a different film
// and does not count. Both titles are normalized.
func hasInsertedSequelNumber(parsed, expected string) bool {
	fields := strings.Fields(parsed)
	expectedFields := strings.Fields(expected)
	if len(fields) != len(expectedFields)+1 {
		return false
	}
	for i := 1; i < len(fields)-1; i++ {
		if len(fields[i]) > 2 || !containsOnlyDigits(fields[i]) || slices.Contains(expectedFields, fields[i]) {
			continue
		}
		rest := strings.Join(append(append([]string(nil), fields[:i]...), fields[i+1:]...), " ")
		if rest == expected || stripLeadingTitleArticle(rest) == stripLeadingTitleArticle(expected) {
			return true
		}
	}
	return false
}

func containsOnlyDigits(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return value != ""
}

func rawTitleHasStrongIdentity(rawTitle, matchedTitle string) bool {
	for _, variant := range rawTitlePrefixVariants(rawTitle) {
		if isStrongTitleIdentity(variant, matchedTitle, similarity.Similarity(matchedTitle, variant)) {
			return true
		}
	}
	return false
}

// stripTrailingTitleYear drops a final 19xx/20xx token from a normalized title.
func stripTrailingTitleYear(title string) string {
	fields := strings.Fields(title)
	if len(fields) < 2 {
		return title
	}
	last := fields[len(fields)-1]
	if len(last) == 4 && (strings.HasPrefix(last, "19") || strings.HasPrefix(last, "20")) {
		if _, err := strconv.Atoi(last); err == nil {
			return strings.Join(fields[:len(fields)-1], " ")
		}
	}
	return title
}

func stripLeadingTitleArticle(title string) string {
	fields := strings.Fields(title)
	if len(fields) <= 1 {
		return title
	}
	switch fields[0] {
	case "the", "a", "an":
		return strings.Join(fields[1:], " ")
	default:
		return title
	}
}
