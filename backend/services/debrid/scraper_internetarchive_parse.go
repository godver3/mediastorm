package debrid

import (
	"fmt"
	"strconv"
	"strings"

	"novastream/internal/mediaresolve"
)

func internetArchiveResultTitle(req SearchRequest, metadata internetArchiveItemMetadata, docTitle, fileTitle, fileName string) (string, bool) {
	title := firstNonEmpty(fileTitle, fileName, metadata.Title.String(), docTitle)
	title = strings.TrimSpace(title)
	if title == "" {
		title = "Internet Archive video"
	}
	if req.Parsed.MediaType != MediaTypeSeries || req.Parsed.Season <= 0 || req.Parsed.Episode <= 0 {
		return title, false
	}

	code := mediaresolve.EpisodeCode{Season: req.Parsed.Season, Episode: req.Parsed.Episode}
	if mediaresolve.CandidateMatchesEpisode(title+" "+fileName, code) {
		return title, false
	}

	text := strings.Join([]string{
		metadata.Title.String(),
		docTitle,
		fileTitle,
		fileName,
		metadata.Description.String(),
	}, " ")
	season, episode, ok := parseInternetArchiveEpisodeText(text)
	if !ok || season != req.Parsed.Season || episode != req.Parsed.Episode {
		return title, false
	}

	showTitle := strings.TrimSpace(req.Parsed.Title)
	if showTitle == "" {
		showTitle = strings.TrimSpace(req.Query)
	}
	if showTitle == "" {
		showTitle = "Internet Archive video"
	}
	return fmt.Sprintf("%s S%02dE%02d - %s", showTitle, season, episode, title), true
}

func parseInternetArchiveEpisodeText(text string) (int, int, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, 0, false
	}
	if match := internetArchiveSeasonEpisodeRE.FindStringSubmatch(text); len(match) == 3 {
		season, seasonErr := strconv.Atoi(match[1])
		episode, episodeErr := strconv.Atoi(match[2])
		return season, episode, seasonErr == nil && episodeErr == nil && season > 0 && episode > 0
	}
	if match := internetArchiveEpisodeSeasonRE.FindStringSubmatch(text); len(match) == 3 {
		episode, episodeErr := strconv.Atoi(match[1])
		season, seasonErr := strconv.Atoi(match[2])
		return season, episode, seasonErr == nil && episodeErr == nil && season > 0 && episode > 0
	}
	return 0, 0, false
}

func parseArchiveSize(size string) int64 {
	if size == "" {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(size), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func addArchiveAttr(attrs map[string]string, key, value string) {
	if value = strings.TrimSpace(value); value != "" {
		attrs[key] = value
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func parsePositiveConfigInt(cfg map[string]string, key string, fallback int) int {
	if cfg == nil {
		return fallback
	}
	value, err := strconv.Atoi(strings.TrimSpace(cfg[key]))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
