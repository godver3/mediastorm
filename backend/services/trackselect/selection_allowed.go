package trackselect

import (
	"strings"

	"novastream/models"
)

// NormalizeAllowedLanguages lowercases, sanitizes and de-duplicates an
// allowed-track-language list.
func NormalizeAllowedLanguages(languages []string) []string {
	seen := make(map[string]struct{}, len(languages))
	normalized := make([]string, 0, len(languages))
	for _, language := range languages {
		code := strings.ToLower(SanitizeLanguageCode(language))
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		normalized = append(normalized, code)
	}
	return normalized
}

// FindAllowedAudioTrack picks the preferred-language audio track when that
// language is allowed, otherwise the first allowed language with a matching
// track. With no allowed-language restriction it is FindAudioTrack.
func FindAllowedAudioTrack(streams []models.AudioStreamInfo, allowedLanguages []string, preferredLanguage string) int {
	allowedLanguages = NormalizeAllowedLanguages(allowedLanguages)
	if len(allowedLanguages) == 0 {
		return FindAudioTrack(streams, preferredLanguage)
	}

	preferredLanguage = strings.ToLower(SanitizeLanguageCode(preferredLanguage))
	if preferredLanguage != "" {
		for _, allowedLanguage := range allowedLanguages {
			if MatchesLanguage(preferredLanguage, "", allowedLanguage) {
				if selected := FindAudioTrack(streams, preferredLanguage); selected >= 0 {
					return selected
				}
				break
			}
		}
	}

	for _, allowedLanguage := range allowedLanguages {
		if selected := FindAudioTrack(streams, allowedLanguage); selected >= 0 {
			return selected
		}
	}
	return -1
}
