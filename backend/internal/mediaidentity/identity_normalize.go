package mediaidentity

import (
	"strings"
)

// HasMatchingExternalID compares provider IDs, excluding display/numbering
// metadata. An absolute episode number is only unique within its own series.
func HasMatchingExternalID(a, b map[string]string) bool {
	a = NormalizeExternalIDs(a)
	b = NormalizeExternalIDs(b)
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for key, value := range a {
		if value == "" || key == "titleId" || key == "absoluteEpisode" {
			continue
		}
		if b[key] == value {
			return true
		}
	}
	return false
}

func addSeriesCandidates(add func(string), externalIDs map[string]string) {
	if v := externalIDs["tvdb"]; v != "" {
		add("tvdb:series:" + v)
		add(v)
	}
	if v := externalIDs["tmdb"]; v != "" {
		add("tmdb:tv:" + v)
		add(v)
	}
	if v := normalizeIMDB(externalIDs["imdb"]); v != "" {
		add("imdb:" + v)
		add(v)
	}
}

func addSourceTitleCandidates(add func(string), externalIDs map[string]string) {
	for _, provider := range []string{"plex", "trakt", "jellyfin"} {
		if v := externalIDs[provider]; v != "" {
			add(provider + ":" + v)
			add(v)
		}
	}
}

func normalizeID(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

func hasProviderPrefix(id string, prefixes ...string) bool {
	id = normalizeID(id)
	for _, prefix := range prefixes {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

func normalizeIMDB(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	id = strings.TrimPrefix(id, "imdb:")
	return id
}

func canonicalExternalIDKey(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "imdb":
		return "imdb"
	case "tmdb":
		return "tmdb"
	case "tvdb":
		return "tvdb"
	case "episodetvdb":
		return "episodeTvdb"
	case "episodetmdb":
		return "episodeTmdb"
	case "episodeimdb":
		return "episodeImdb"
	case "episodetrakt":
		return "episodeTrakt"
	case "absoluteepisode":
		return "absoluteEpisode"
	case "titleid":
		return "titleId"
	default:
		return strings.ToLower(strings.TrimSpace(key))
	}
}
