package debrid

import (
	"fmt"
	"strings"

	"novastream/models"
)

func normalizeScrapeResult(res ScrapeResult) models.NZBResult {
	// Determine Link - prefer magnet, fall back to torrent URL
	link := safeString(res.Magnet)
	if link == "" && res.TorrentURL != "" {
		link = safeString(res.TorrentURL)
	}

	result := models.NZBResult{
		Title:       safeString(res.Title),
		Indexer:     safeString(res.Indexer),
		GUID:        "",
		Link:        link,
		DownloadURL: link,
		SizeBytes:   res.SizeBytes,
		PublishDate: res.PublishDate,
		Categories:  nil,
		Attributes:  map[string]string{},
		ServiceType: models.ServiceTypeDebrid,
	}

	if res.InfoHash != "" {
		lowered := strings.ToLower(res.InfoHash)
		result.Attributes["infoHash"] = lowered
		result.GUID = fmt.Sprintf("magnet:%s", lowered)
	}
	// Store torrent URL for downloading .torrent file when no magnet/infohash available
	if res.TorrentURL != "" {
		result.Attributes["torrentURL"] = res.TorrentURL
	}
	if res.FileIndex >= 0 {
		result.Attributes["fileIndex"] = fmt.Sprintf("%d", res.FileIndex)
	}
	if res.Provider != "" {
		result.Attributes["tracker"] = res.Provider
	}
	if res.Resolution != "" {
		result.Attributes["resolution"] = res.Resolution
	}
	if res.Seeders > 0 {
		result.Attributes["seeders"] = fmt.Sprintf("%d", res.Seeders)
	}
	if len(res.Languages) > 0 {
		result.Attributes["languages"] = strings.Join(res.Languages, ",")
	}
	if res.MetaName != "" {
		result.Attributes["titleName"] = res.MetaName
	}
	if res.MetaID != "" {
		result.Attributes["titleId"] = res.MetaID
	}
	if res.Source != "" {
		result.Attributes["source"] = res.Source
	}
	if result.GUID == "" && result.Link != "" {
		result.GUID = result.Link
	}
	for key, value := range res.Attributes {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			continue
		}
		if _, exists := result.Attributes[key]; exists {
			continue
		}
		result.Attributes[key] = value
	}
	annotateDirectStreamCacheHint(result.Attributes)
	return result
}

func safeString(value string) string {
	return strings.TrimSpace(value)
}

func decorateResultWithParsedMetadata(result *models.NZBResult, parsed ParsedQuery) {
	if result == nil {
		return
	}
	if result.Attributes == nil {
		result.Attributes = map[string]string{}
	}

	if parsed.Title != "" {
		if _, ok := result.Attributes["targetTitle"]; !ok {
			result.Attributes["targetTitle"] = strings.TrimSpace(parsed.Title)
		}
	}
	if parsed.MediaType != "" {
		if _, ok := result.Attributes["targetMediaType"]; !ok {
			result.Attributes["targetMediaType"] = string(parsed.MediaType)
		}
	}
	if parsed.Season > 0 {
		if _, ok := result.Attributes["targetSeason"]; !ok {
			result.Attributes["targetSeason"] = fmt.Sprintf("%d", parsed.Season)
		}
	}
	if parsed.Episode > 0 {
		if _, ok := result.Attributes["targetEpisode"]; !ok {
			result.Attributes["targetEpisode"] = fmt.Sprintf("%d", parsed.Episode)
		}
	}
	if parsed.Season > 0 && parsed.Episode > 0 {
		code := fmt.Sprintf("S%02dE%02d", parsed.Season, parsed.Episode)
		if _, ok := result.Attributes["targetEpisodeCode"]; !ok {
			result.Attributes["targetEpisodeCode"] = code
		}
	}
}
