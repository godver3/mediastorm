package debrid

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"novastream/internal/apiusage"
)

// normalizeResolution converts various resolution formats to standard format
func normalizeResolution(res string) string {
	if res == "" {
		return ""
	}

	res = strings.ToLower(strings.TrimSpace(res))

	switch {
	case strings.Contains(res, "2160") || strings.Contains(res, "4k") || strings.Contains(res, "uhd"):
		return "2160p"
	case strings.Contains(res, "1080"):
		return "1080p"
	case strings.Contains(res, "720"):
		return "720p"
	case strings.Contains(res, "480") || strings.Contains(res, "sd"):
		return "480p"
	default:
		// Return as-is if it looks like a resolution format
		if regexp.MustCompile(`^\d{3,4}p?$`).MatchString(res) {
			if !strings.HasSuffix(res, "p") {
				return res + "p"
			}
			return res
		}
		return res
	}
}

// TestConnection tests the Zilean connection by making a simple query.
func (z *ZileanScraper) TestConnection(ctx context.Context) error {
	// Try a simple search to test connection
	params := url.Values{}
	params.Set("Query", "test")

	apiURL := fmt.Sprintf("%s/dmm/filtered?%s", z.baseURL, params.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	resp, err := apiusage.Do(z.httpClient, z.Name(), "Connection test", req)
	if err != nil {
		return fmt.Errorf("connection failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("zilean returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return nil
}
