package debrid

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"novastream/internal/apiusage"
	"novastream/models"
)

// parseResponse parses the Torznab XML response into ScrapeResults.
func (j *JackettScraper) parseResponse(body []byte) ([]ScrapeResult, error) {
	var rss torznabRSS
	if err := xml.Unmarshal(body, &rss); err != nil {
		return nil, fmt.Errorf("parse XML: %w", err)
	}

	var results []ScrapeResult
	seen := make(map[string]struct{})

	for _, item := range rss.Channel.Items {
		// Extract attributes from torznab:attr elements
		attrs := make(map[string]string)
		for _, attr := range item.Attrs {
			attrs[attr.Name] = attr.Value
		}

		// Get infohash - try multiple sources
		infoHash := strings.ToLower(attrs["infohash"])
		if infoHash == "" {
			// Try to extract from magnet link
			infoHash = jackettExtractInfoHash(item.GUID)
			if infoHash == "" {
				infoHash = jackettExtractInfoHash(item.Link)
			}
		}

		// Get download URL - this could be a magnet link or a torrent file URL
		downloadURL := item.Link
		if downloadURL == "" {
			downloadURL = item.GUID
		}
		if downloadURL == "" {
			downloadURL = item.Enclosure.URL
		}

		// Determine if we have a magnet link or a torrent file URL
		var magnet, torrentURL string
		if strings.HasPrefix(downloadURL, "magnet:") {
			magnet = downloadURL
		} else if downloadURL != "" {
			// It's likely a torrent file download URL
			torrentURL = downloadURL
		}

		// Build magnet from infohash if we have it but no magnet
		if magnet == "" && infoHash != "" {
			magnet = buildMagnetFromHash(infoHash, item.Title)
		}

		// Skip results that have neither magnet, infohash, nor torrent URL
		if magnet == "" && infoHash == "" && torrentURL == "" {
			log.Printf("[jackett] Skipping result with no magnet/infohash/torrent URL: %s", item.Title)
			continue
		}

		// Deduplicate - prefer infohash, fall back to torrent URL
		dedupeKey := infoHash
		if dedupeKey == "" {
			dedupeKey = torrentURL
		}
		if dedupeKey != "" {
			if _, exists := seen[dedupeKey]; exists {
				continue
			}
			seen[dedupeKey] = struct{}{}
		}

		// Get seeders
		seeders := 0
		if s, ok := attrs["seeders"]; ok {
			seeders, _ = strconv.Atoi(s)
		}

		// Get size - prefer enclosure length, then size element, then attribute
		size := item.Size
		if size == 0 && item.Enclosure.Length > 0 {
			size = item.Enclosure.Length
		}
		if size == 0 {
			if s, ok := attrs["size"]; ok {
				size, _ = strconv.ParseInt(s, 10, 64)
			}
		}

		// Extract resolution from title
		resolution := extractResolution(item.Title)

		// Get tracker/indexer name
		tracker := attrs["tracker"]
		if tracker == "" {
			tracker = attrs["jackettindexer"]
		}
		if tracker == "" {
			tracker = "unknown"
		}

		result := ScrapeResult{
			Title:       item.Title,
			Indexer:     j.Name(),
			Magnet:      magnet,
			InfoHash:    infoHash,
			TorrentURL:  torrentURL,
			FileIndex:   -1, // Jackett doesn't provide file index
			SizeBytes:   size,
			PublishDate: parseScraperPublishDate(item.PubDate),
			Seeders:     seeders,
			Provider:    tracker, // Keep the individual tracker/indexer name
			Languages:   nil,     // Jackett doesn't typically provide language info
			Resolution:  resolution,
			Source:      j.Name(),
			ServiceType: models.ServiceTypeDebrid,
			Attributes:  attrs,
		}

		results = append(results, result)
	}

	return results, nil
}

// jackettExtractInfoHash extracts the info hash from a magnet link.
func jackettExtractInfoHash(link string) string {
	if !strings.HasPrefix(link, "magnet:") {
		return ""
	}

	// Look for xt=urn:btih:HASH
	re := regexp.MustCompile(`xt=urn:btih:([a-fA-F0-9]{40}|[a-zA-Z2-7]{32})`)
	matches := re.FindStringSubmatch(link)
	if len(matches) >= 2 {
		return strings.ToLower(matches[1])
	}
	return ""
}

// buildMagnetFromHash creates a basic magnet link from an info hash.
func buildMagnetFromHash(hash, title string) string {
	encodedTitle := url.QueryEscape(title)
	return fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=%s", hash, encodedTitle)
}

// extractResolution parses resolution from a release title.
func extractResolution(title string) string {
	switch {
	case resolution2160Pattern.MatchString(title):
		return "4K"
	case resolution1080Pattern.MatchString(title):
		return "1080p"
	case resolution720Pattern.MatchString(title):
		return "720p"
	case resolution480Pattern.MatchString(title) || resolutionSDPattern.MatchString(title):
		return "480p"
	default:
		return ""
	}
}

// TestConnection tests the Jackett connection by fetching capabilities.
func (j *JackettScraper) TestConnection(ctx context.Context) error {
	params := url.Values{}
	params.Set("apikey", j.apiKey)
	params.Set("t", "caps")

	apiURL := j.buildAPIURL(params)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := apiusage.Do(j.httpClient, j.Name(), "Connection test", req)
	if err != nil {
		return fmt.Errorf("connection failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("jackett returned status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}
