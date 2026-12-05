package indexer

import (
	"context"
	"log"
	"strings"
	"unicode"

	"novastream/config"
	"novastream/internal/mediaidentity"
	"novastream/services/debrid"
	"novastream/utils/filter"
	"novastream/utils/language"
)

// resolveSearchTitles resolves release titles, keeping the query budget separate
// from title identity. An alias outside the search budget can still identify a
// release returned by the canonical query or an IMDb-based scraper.
// maxAlternateTitleSearchesCap bounds the alternate titles searched per item
// whatever the setting says (0 used to mean unlimited). Each title is a
// separate query to every indexer, so 18 aliases across 9 indexers turned
// one item into ~160 indexer hits.
const maxAlternateTitleSearchesCap = 3

// effectiveMaxAlternateTitles applies maxAlternateTitleSearchesCap to the
// configured limit; 0 (unlimited) and larger values become the cap.
func effectiveMaxAlternateTitles(configured int) int {
	if configured <= 0 || configured > maxAlternateTitleSearchesCap {
		return maxAlternateTitleSearchesCap
	}
	return configured
}

// maxPresetTitleLanguages bounds the languages a quality preset adds to the
// searched titles, besides the metadata language and English.
const maxPresetTitleLanguages = 2

// presetTitleLanguages returns the metadata languages (ISO 639-2/T) of the
// languages the search's quality preset favours, best first, so a preset
// that prefers German releases also searches the German title when the
// profile displays English metadata.
func (s *Service) presetTitleLanguages(ctx context.Context, opts SearchOptions, settings config.Settings) []string {
	preset := opts.activePreset
	if !opts.presetResolved {
		preset = s.resolveQualityPreset(ctx, opts, settings)
	}
	if preset == nil || preset.Evaluator == nil {
		return nil
	}
	var codes []string
	for _, lang := range preset.Evaluator.PreferredLanguages() {
		if code := lang.ISOCode(); code != "" {
			codes = append(codes, code)
		}
	}
	return codes
}

// resolveSearchTitles resolves the titles to search and to identify releases
// by. The localized titles in metadataLanguage and English are required
// searches. Those in titleLanguages (the preset's, at most
// maxPresetTitleLanguages besides the required ones) come next, then the
// aliases, within maxAlternates.
func (s *Service) resolveSearchTitles(ctx context.Context, opts SearchOptions, metadataLanguage string, titleLanguages []string, maxAlternates int) (searchTitles, filterTitles, requiredTitles []string) {
	maxAlternates = effectiveMaxAlternateTitles(maxAlternates)
	aliases := s.resolveAlternateTitles(ctx, opts, metadataLanguage, 0)
	// Hydrated aliases are plain names in provider order. Resolve the localized
	// main title through the language-scoped metadata cache instead of guessing
	// its language from that order (or from TMDB country codes).
	query := strings.TrimSpace(debrid.ParseQueryWithYear(opts.Query, opts.Year).Title)
	if query == "" {
		query = strings.TrimSpace(opts.Query)
	}
	var presetTitles []string
	if resolver, ok := s.metadata.(metadataLocalizedTitleResolver); ok && (strings.TrimSpace(metadataLanguage) != "" || len(titleLanguages) > 0) {
		var languages []string
		required := 0
		addLanguage := func(lang string) bool {
			lang = strings.TrimSpace(lang)
			if lang == "" {
				return false
			}
			for _, have := range languages {
				if language.HasPreferredLanguage(have, lang) {
					return false
				}
			}
			languages = append(languages, lang)
			return true
		}
		if addLanguage(metadataLanguage) {
			required++
		}
		if addLanguage("eng") {
			required++
		}
		for _, lang := range titleLanguages {
			if len(languages)-required == maxPresetTitleLanguages {
				break
			}
			addLanguage(lang)
		}
		for i, lang := range languages {
			title, err := resolver.ResolveSearchTitle(ctx, opts.MediaType, query, opts.Year, opts.IMDBID, lang)
			if err != nil {
				log.Printf("[indexer] release-title resolution failed query=%q language=%q err=%v", query, lang, err)
			}
			if title == nil {
				continue
			}
			name := strings.TrimSpace(title.Name)
			if name == "" || strings.EqualFold(name, query) {
				continue
			}
			names := []string{name}
			// German release names spell umlauts out ("Phoenix" for "Phönix").
			if language.HasPreferredLanguage(lang, "deu") {
				if german := filter.GermanTransliteration(name); german != name {
					names = append(names, german)
				}
			}
			switch {
			case i < required:
				requiredTitles = append(requiredTitles, names...)
			case latinScript(name):
				// A preset's title in another script would be searched as its
				// unidecode reading, which rarely matches release names.
				presetTitles = append(presetTitles, names...)
			default:
				filterTitles = append(filterTitles, names...)
			}
		}
	}
	requiredTitles = combineFilterTitles(requiredTitles)
	filterTitles = combineFilterTitles(opts.AlternateTitles, requiredTitles, presetTitles, filterTitles, aliases)
	searchTitles = combineFilterTitles(requiredTitles, presetTitles, aliases)
	parsed := debrid.ParseQueryWithYear(opts.Query, opts.Year)
	// A parent anthology name must be searched with its mapped season, never
	// with the standalone catalog season. buildSearchQueries adds that request.
	searchTitles = mediaidentity.UnscopedReleaseTitles(searchTitles, query, opts.TitleID, parsed.Season, parsed.Episode, opts.Numbering)
	filterTitles = mediaidentity.UnscopedReleaseTitles(filterTitles, query, opts.TitleID, parsed.Season, parsed.Episode, opts.Numbering)
	requiredTitles = mediaidentity.UnscopedReleaseTitles(requiredTitles, query, opts.TitleID, parsed.Season, parsed.Episode, opts.Numbering)
	// English and the profile's metadata title always fit, even when the
	// configured alternate limit is smaller. Remaining slots go to the
	// preset's titles, then aliases.
	budget := maxAlternates
	if budget > 0 {
		if budget < len(requiredTitles) {
			budget = len(requiredTitles)
		}
		if len(searchTitles) > budget {
			searchTitles = searchTitles[:budget]
		}
	}
	return searchTitles, filterTitles, requiredTitles
}

// latinScript reports whether every letter of s is a Latin letter.
func latinScript(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			return false
		}
	}
	return true
}
