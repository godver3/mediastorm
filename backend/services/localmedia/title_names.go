package localmedia

import (
	"math"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"novastream/models"
)

// How well the name of a release and that of a title go together.

func metadataConfidence(detected detectedTitle, result models.SearchResult) float64 {
	nameScore := titleNameScore(detected.title, result.Title)
	yearScore := 0.5
	if detected.year == 0 || result.Title.Year == 0 {
		yearScore = 0.55
	} else if detected.year == result.Title.Year {
		yearScore = 1
	} else if absInt(detected.year-result.Title.Year) == 1 {
		yearScore = 0.7
	} else {
		yearScore = 0.2
	}
	searchScore := math.Min(float64(result.Score)/100.0, 1.0)
	if result.Score == 0 {
		searchScore = 0.5
	}
	return (nameScore * 0.65) + (yearScore * 0.2) + (searchScore * 0.15)
}

// titleNameScore compares a release's name with a title's. The names a title
// has elsewhere only count when they are the same: there are many, and some
// are short.
func titleNameScore(name string, title models.Title) float64 {
	score := similarityScore(name, title.Name)
	if score >= otherNameScore {
		return score
	}
	for _, other := range append([]string{title.OriginalName}, title.AlternateTitles...) {
		if sameName(name, other) {
			return otherNameScore
		}
	}
	return score
}

func similarityScore(a, b string) float64 {
	score := 0.0
	for _, na := range nameForms(a) {
		for _, nb := range nameForms(b) {
			score = max(score, normalizedSimilarity(na, nb))
		}
	}
	return score
}

func sameName(a, b string) bool {
	formsB := nameForms(b)
	return slices.ContainsFunc(nameForms(a), func(form string) bool { return slices.Contains(formsB, form) })
}

func normalizedSimilarity(na, nb string) float64 {
	if na == nb {
		return 1
	}

	tokensA := strings.Fields(na)
	tokensB := strings.Fields(nb)
	set := make(map[string]struct{}, len(tokensA))
	for _, token := range tokensA {
		set[token] = struct{}{}
	}
	matches := 0
	for _, token := range tokensB {
		if _, ok := set[token]; ok {
			matches++
		}
	}

	tokenScore := float64(matches) / float64(max(len(tokensA), len(tokensB)))
	if strings.Contains(na, nb) || strings.Contains(nb, na) {
		tokenScore = math.Max(tokenScore, 0.85)
	}
	return tokenScore
}

// nameForms are the ways a release may write a name: "Für" as "fuer" or
// "fur", "Grey's" as "greys" or "grey s", "Law & Order" as "law and order" or
// "law order", "三体 Three Body" as "three body". A name without letters and
// digits has none.
func nameForms(value string) []string {
	forms := []string{norm.NFC.String(strings.ToLower(value))}
	for _, spelling := range nameSpellings {
		for _, form := range forms {
			if other := spelling.Replace(form); other != form {
				forms = append(forms, other)
			}
		}
	}
	for i, form := range forms {
		forms[i] = normalizeName(form)
		if latin := latinWords(forms[i]); latin != "" {
			forms = append(forms, latin)
		}
	}
	slices.Sort(forms)
	return slices.DeleteFunc(slices.Compact(forms), func(form string) bool { return form == "" })
}

var (
	nameSpellings = []*strings.Replacer{
		strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue"),
		strings.NewReplacer("'", " ", "’", " ", "‘", " ", "`", " ", "´", " "),
		strings.NewReplacer("&", " "),
	}
	plainLetters = strings.NewReplacer("ß", "ss", "ø", "o", "æ", "ae", "œ", "oe", "ł", "l", "đ", "d", "ð", "d", "þ", "th",
		"'", "", "’", "", "‘", "", "`", "", "´", "", "&", " and ")
)

// latinWords leaves out the words of other scripts, "" when no Latin word is left.
func latinWords(name string) string {
	hasLatin := false
	words := slices.DeleteFunc(strings.Fields(name), func(word string) bool {
		latin := strings.ContainsFunc(word, func(r rune) bool { return unicode.Is(unicode.Latin, r) })
		hasLatin = hasLatin || latin
		return !latin && strings.ContainsFunc(word, unicode.IsLetter)
	})
	if !hasLatin {
		return ""
	}
	return strings.Join(words, " ")
}

// normalizeName leaves lower case words without accents and punctuation.
func normalizeName(value string) string {
	value = norm.NFD.String(plainLetters.Replace(strings.ToLower(value)))
	words := strings.FieldsFunc(value, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
	for i, word := range words {
		word = strings.Map(func(r rune) rune {
			if unicode.Is(unicode.Mn, r) {
				return -1
			}
			return r
		}, word)
		if word == "und" {
			word = "and"
		}
		words[i] = word
	}
	return strings.Join(strings.Fields(strings.Join(words, " ")), " ")
}

// titleQueries are the names to search for a title by: release names spell
// umlauts out, and the providers do not find "Rückkehr" by "Rueckkehr".
func titleQueries(title string) []string {
	title = strings.Join(strings.Fields(title), " ")
	queries := []string{title}
	for _, uell := range []bool{false, true} { // "aktuell", but "Müll"
		words := strings.Fields(title)
		for i, word := range words {
			if uell || !strings.Contains(strings.ToLower(word), "uell") {
				words[i] = restoreUmlauts(word)
			}
		}
		if restored := strings.Join(words, " "); !slices.Contains(queries, restored) {
			queries = append(queries, restored)
		}
	}
	return queries
}

// restoreUmlauts writes "Rueckkehr" as "Rückkehr", but leaves "neue", "Bauer",
// "Quelle", "Blue" and "Michael": there the letters are not an umlaut.
func restoreUmlauts(word string) string {
	lower := strings.ToLower(word)
	if len(lower) != len(word) {
		return word
	}
	var b strings.Builder
	for i := 0; i < len(word); i++ {
		umlaut := ""
		if i+2 < len(word) && lower[i+1] == 'e' && !(lower[i+2] == 'l' && i+3 == len(word) && lower[i] != 'o') {
			switch lower[i] {
			case 'a':
				umlaut = "ä"
			case 'o':
				umlaut = "ö"
			case 'u':
				if i == 0 || !strings.ContainsRune("aeoq", rune(lower[i-1])) {
					umlaut = "ü"
				}
			}
		}
		if umlaut == "" {
			b.WriteByte(word[i])
			continue
		}
		if word[i] != lower[i] {
			umlaut = strings.ToUpper(umlaut)
		}
		b.WriteString(umlaut)
		i++
	}
	return b.String()
}
