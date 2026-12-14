package filter

import (
	"html"
	"log"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/mozillazg/go-unidecode"
	"golang.org/x/text/unicode/norm"

	"novastream/models"
	"novastream/utils/parsett"
	"novastream/utils/similarity"
)

func normalizePackSizeMetadata(result *models.NZBResult, parsed *parsett.ParsedTitle, isCompletePack bool, opts Options) {
	if result == nil || parsed == nil || result.SizeBytes <= 0 {
		return
	}

	isMultiEpisodePack := len(parsed.Episodes) > 1
	isPack := isCompletePack || (len(parsed.Seasons) > 0 && len(parsed.Episodes) == 0) || isMultiEpisodePack
	_, hasFileIndex := result.Attributes["fileIndex"]
	if !isPack {
		return
	}

	episodeCount := 0
	if isMultiEpisodePack {
		episodeCount = len(parsed.Episodes)
	} else {
		episodeCount = getPackEpisodeCount(parsed.Seasons, isCompletePack, opts.EpisodeResolver, opts.TotalSeriesEpisodes)
	}
	result.EpisodeCount = episodeCount
	result.SizePerFile = hasFileIndex

	sizeGB := float64(result.SizeBytes) / (1024 * 1024 * 1024)
	if hasFileIndex {
		log.Printf("[filter] Pack uses per-file size: %q - %.2f GB/item, %d item(s)", result.Title, sizeGB, episodeCount)
	} else if episodeCount > 0 {
		effectiveGB := float64(result.EffectiveItemSizeBytes()) / (1024 * 1024 * 1024)
		log.Printf("[filter] Pack uses estimated item size: %q - %.2f GB total / %d item(s) = %.2f GB/item",
			result.Title, sizeGB, episodeCount, effectiveGB)
	} else {
		log.Printf("[filter] Pack size scope unresolved: %q - %.2f GB total with unknown item count", result.Title, sizeGB)
	}
}

// hasDolbyVision checks if the HDR formats include Dolby Vision
func hasDolbyVision(hdrFormats []string) bool {
	for _, format := range hdrFormats {
		lower := strings.ToLower(format)
		if lower == "dv" || lower == "dolby vision" || strings.Contains(lower, "dolby") {
			return true
		}
	}
	return false
}

// titleWithParsedYear returns the parsed title with the parsed year after it
// when that, and not the parsed title alone, is one of the expected titles
// ("Doctor Who" stays as parsed even with an alias "Doctor Who (2005)").
func titleWithParsedYear(parsed *parsett.ParsedTitle, titles []string) (string, bool) {
	if parsed.Year == 0 {
		return "", false
	}
	withYear := strings.TrimSpace(parsed.Title + " " + strconv.Itoa(parsed.Year))
	normalized, alone := normalizeForContainment(withYear), normalizeForContainment(parsed.Title)
	found := false
	for _, title := range titles {
		switch normalizeForContainment(title) {
		case alone:
			return "", false
		case normalized:
			found = true
		}
	}
	return withYear, found
}

// episodesAreTitleNumbers reports whether every parsed episode number is a word
// of both the parsed and the expected title, with no season or volume parsed.
// The release year also counts: after a year in the title the parser can read
// it as an episode ("Wonder.Woman.1984.2020").
func episodesAreTitleNumbers(parsed *parsett.ParsedTitle, expectedTitle string, expectedYear int) bool {
	if len(parsed.Episodes) == 0 || len(parsed.Seasons) > 0 || len(parsed.Volumes) > 0 {
		return false
	}
	words := func(title string) map[string]bool {
		set := map[string]bool{}
		for _, word := range strings.Fields(normalizeForContainment(title)) {
			set[word] = true
		}
		return set
	}
	inParsed, inExpected := words(parsed.Title), words(expectedTitle)
	for _, episode := range parsed.Episodes {
		if expectedYear > 0 && abs(episode-expectedYear) <= MaxYearDifference {
			continue
		}
		number := strconv.Itoa(episode)
		if !inParsed[number] || !inExpected[number] {
			return false
		}
	}
	return true
}

// missesTitleYear reports whether a release names the expected title without
// the year that is part of it ("Blade Runner" for "Blade Runner 2099"). A year
// that fits the expected year only tells same-named titles apart, as does one
// in brackets, so releases may leave it out.
func missesTitleYear(releaseTitle, parsedTitle, matchedTitle string, expectedYear int) bool {
	if expectedYear <= 0 || strings.HasSuffix(matchedTitle, ")") || strings.HasSuffix(matchedTitle, "]") {
		return false
	}
	expected := normalizeForContainment(matchedTitle)
	base := stripTrailingTitleYear(expected)
	if base == expected || stripLeadingTitleArticle(normalizeForContainment(parsedTitle)) != stripLeadingTitleArticle(base) {
		return false
	}
	titleYear := expected[len(expected)-4:]
	if year, err := strconv.Atoi(titleYear); err != nil || abs(year-expectedYear) <= MaxYearDifference {
		return false
	}
	return !slices.Contains(yearWordPattern.FindAllString(releaseTitle, -1), titleYear)
}

// titleYears returns the year-like numbers that are part of the titles
// themselves ("Blade Runner 2099", "1923", "2001: A Space Odyssey"). A year
// that also fits the expected year ("Doctor Who (2005)") is left out: in a
// release name it still marks the release year.
func titleYears(titles []string, expectedYear int) map[int]bool {
	years := map[int]bool{}
	for _, title := range titles {
		for _, token := range yearWordPattern.FindAllString(title, -1) {
			if year, err := strconv.Atoi(token); err == nil && abs(year-expectedYear) > MaxYearDifference {
				years[year] = true
			}
		}
	}
	return years
}

// releaseYearOutsideTitle returns the release year to check. The parser reads
// a year that is part of the title as the release year, which then fails the
// year check on every release of that title. Such a year is ignored, and the
// first other year in the release name is used instead (0 when there is none).
func releaseYearOutsideTitle(releaseTitle string, parsedYear int, isMovie bool, inTitle map[int]bool) int {
	if parsedYear == 0 || !inTitle[parsedYear] {
		return parsedYear
	}
	seen := 0
	for _, token := range yearWordPattern.FindAllString(releaseTitle, -1) {
		year, err := strconv.Atoi(token)
		if err != nil {
			continue
		}
		if !inTitle[year] {
			return year
		}
		// A movie's title year named twice ("1984.1984") is also the release
		// year. In a series the repeat can be an episode name ("1923.S01E01.1923").
		if isMovie && year == parsedYear {
			seen++
		}
	}
	if seen > 1 {
		return parsedYear
	}
	return 0
}

func matchingYearFromRange(title string, expectedYear int) int {
	for _, match := range yearRangePattern.FindAllStringSubmatch(title, -1) {
		if len(match) < 3 {
			continue
		}
		start, startErr := strconv.Atoi(match[1])
		end, endErr := strconv.Atoi(match[2])
		if startErr != nil || endErr != nil {
			continue
		}
		if start > end {
			start, end = end, start
		}
		if expectedYear >= start && expectedYear <= end {
			return expectedYear
		}
	}
	return 0
}

// ShouldFilter determines if filtering should be applied based on the title
func ShouldFilter(title string) bool {
	return strings.TrimSpace(title) != ""
}

func normalizeCandidateTitles(primary string, alternates []string) []string {
	seen := make(map[string]struct{})
	var titles []string
	add := func(value string) {
		trimmed := strings.TrimSpace(html.UnescapeString(value))
		if trimmed == "" {
			return
		}
		lowered := strings.ToLower(trimmed)
		if _, exists := seen[lowered]; exists {
			return
		}
		seen[lowered] = struct{}{}
		titles = append(titles, trimmed)
	}
	addWithRomanization := func(value string) {
		add(value)
		if unbranded := stripReleaseBrandPrefix(value); unbranded != "" {
			add(unbranded)
		}
		if romanized := romanizeJapanese(value); romanized != "" {
			add(romanized)
		}
		// Release names spell German umlauts out ("Phönix" -> "Phoenix");
		// stripping the marks ("Phonix") would not match them.
		if german := GermanTransliteration(value); german != value {
			add(german)
		}
	}
	addFormulaOneAlias := func(value string) {
		normalized := normalizeFormulaOneTitle(value)
		switch normalized {
		case "formula 1":
			add("F1")
			add("Formula")
			add("Formula1")
		case "f1":
			add("Formula 1")
			add("Formula1")
		}
		if normalized != "formula 1" && normalized != "f1" && len(formulaOneEventTerms(value)) > 0 {
			add("Formula 1")
			add("Formula1")
			add("F1")
			add("Formula")
		}
	}
	addWithRomanization(primary)
	addFormulaOneAlias(primary)
	for _, alt := range alternates {
		addWithRomanization(alt)
		addFormulaOneAlias(alt)
	}
	return titles
}

// GermanTransliteration spells out German umlauts and ß the way release
// names do ("Orden des Phönix" -> "Orden des Phoenix"). Other characters are
// left alone.
func GermanTransliteration(value string) string {
	return germanTransliterator.Replace(norm.NFC.String(value))
}

func romanizeJapanese(value string) string {
	if !containsJapaneseRune(value) {
		return ""
	}
	romanized := strings.TrimSpace(unidecode.Unidecode(value))
	if romanized == "" {
		return ""
	}
	romanized = strings.Join(strings.Fields(romanized), " ")
	if romanized == "" {
		return ""
	}
	return romanized
}

func containsJapaneseRune(value string) bool {
	for _, r := range value {
		switch {
		case unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Han):
			return true
		case r >= 0xFF66 && r <= 0xFF9D: // Half-width Katakana
			return true
		}
	}
	return false
}

func bestTitleSimilarityForMedia(candidates []string, parsedTitle string, isMovie bool, rawTitle ...string) (float64, string) {
	if len(candidates) == 0 {
		return 0.0, ""
	}
	var (
		bestScore     float64
		bestCandidate string
	)

	parsedTitles := parsedTitleVariants(parsedTitle)
	for _, raw := range rawTitle {
		for _, variant := range rawTitlePrefixVariants(raw) {
			parsedTitles = appendUniqueTitleVariant(parsedTitles, variant)
		}
	}

	for _, candidate := range candidates {
		normalizedCandidate := normalizeForContainment(candidate)
		for _, parsedVariant := range parsedTitles {
			if isMovie && movieInstallmentMismatch(parsedVariant, candidate) {
				continue
			}
			score := similarity.Similarity(candidate, parsedVariant)

			// Also check containment: if one title contains the other as a whole word/phrase,
			// consider it a high-confidence match. This handles cases like:
			// - "F1 The Movie" contains "F1" (TMDB original title)
			// - "The Matrix Reloaded" contains "Matrix Reloaded"
			normalizedParsed := normalizeForContainment(parsedVariant)
			if containmentScore := titleContainmentScore(normalizedParsed, normalizedCandidate); containmentScore > score {
				score = containmentScore
			}

			if score > bestScore {
				bestScore = score
				bestCandidate = candidate
			}
		}
	}
	return bestScore, bestCandidate
}

func appendUniqueTitleVariant(variants []string, value string) []string {
	value = strings.TrimSpace(html.UnescapeString(value))
	if value == "" {
		return variants
	}
	key := strings.ToLower(value)
	for _, existing := range variants {
		if strings.ToLower(strings.TrimSpace(existing)) == key {
			return variants
		}
	}
	return append(variants, value)
}

func rawTitlePrefixVariants(title string) []string {
	normalized := normalizeForContainment(title)
	fields := strings.Fields(normalized)
	if len(fields) < 2 {
		return nil
	}

	cut := len(fields)
	for i := 0; i < len(fields); i++ {
		if isReleaseBoundaryToken(fields, i) {
			cut = i
			break
		}
	}
	if cut < 2 || cut >= len(fields) {
		return nil
	}

	prefix := strings.Join(fields[:cut], " ")
	if strings.TrimSpace(prefix) == "" {
		return nil
	}
	return []string{prefix}
}

func isReleaseBoundaryToken(fields []string, idx int) bool {
	token := fields[idx]
	if episodeCodeTokenPattern.MatchString(token) || seasonOnlyTokenPattern.MatchString(token) {
		return true
	}
	if idx > 0 && yearTokenPattern.MatchString(token) {
		return true
	}
	if isReleaseDateTokenSequence(fields, idx) {
		return true
	}
	if _, skip := releaseBoundaryTokens[token]; skip {
		return true
	}
	if _, tag := releaseLanguageTags[token]; tag && idx > 0 && idx+1 < len(fields) {
		next := fields[idx+1]
		_, boundary := releaseBoundaryTokens[next]
		_, language := releaseLanguageTags[next]
		return boundary || language || next == "dl" || next == "ml" || yearTokenPattern.MatchString(next)
	}
	return false
}

func isReleaseDateTokenSequence(fields []string, idx int) bool {
	if idx+2 >= len(fields) {
		return false
	}
	year, err := strconv.Atoi(fields[idx])
	if err != nil || year < 1900 || year > 2100 {
		return false
	}
	month, err := strconv.Atoi(fields[idx+1])
	if err != nil || month < 1 || month > 12 {
		return false
	}
	day, err := strconv.Atoi(fields[idx+2])
	if err != nil || day < 1 || day > 31 {
		return false
	}
	return true
}

func parsedTitleVariants(title string) []string {
	seen := make(map[string]struct{})
	var variants []string
	add := func(value string) {
		value = strings.TrimSpace(html.UnescapeString(value))
		if value == "" {
			return
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		variants = append(variants, value)
	}

	add(title)
	if unbranded := stripReleaseBrandPrefix(title); unbranded != "" {
		add(unbranded)
	}
	if stripped := stripFlattenedAnimeReleaseGroupPrefix(title); stripped != "" {
		add(stripped)
	}
	normalized := normalizeFormulaOneTitle(title)
	switch normalized {
	case "formula 1":
		add("F1")
		add("Formula")
	case "f1":
		add("Formula 1")
		add("F1")
	}
	return variants
}

func stripReleaseBrandPrefix(title string) string {
	normalized := normalizeForContainment(title)
	for _, prefix := range []string{"dc showcase shorts ", "dc showcase "} {
		if remainder, ok := strings.CutPrefix(normalized, prefix); ok {
			return strings.TrimSpace(remainder)
		}
	}
	return ""
}
