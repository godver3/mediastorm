package debrid

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// DeleteTorrent removes a torrent from AllDebrid.
func (c *AllDebridClient) DeleteTorrent(ctx context.Context, torrentID string) error {
	if c.apiKey == "" {
		return fmt.Errorf("alldebrid API key not configured")
	}

	trimmedID := strings.TrimSpace(torrentID)
	if trimmedID == "" {
		return fmt.Errorf("torrent ID is required")
	}

	endpoint := c.buildURL("/magnet/delete")

	formData := url.Values{}
	formData.Set("agent", c.agent)
	formData.Set("id", trimmedID)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formData.Encode()))
	if err != nil {
		return fmt.Errorf("build delete torrent request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.doRequest(req)
	if err != nil {
		return fmt.Errorf("delete torrent request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("alldebrid authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response body: %w", err)
	}

	var result allDebridResponse[interface{}]
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("decode delete response: %w (body: %s)", err, string(body))
	}

	if result.Status != "success" {
		errMsg := "unknown error"
		if result.Error != nil {
			errMsg = allDebridErrorText(result.Error.Code, result.Error.Message)
		}
		return fmt.Errorf("delete torrent failed: %s", errMsg)
	}

	log.Printf("[alldebrid] torrent %s deleted", torrentID)
	return nil
}

// UnrestrictLink converts an AllDebrid link to an actual download URL.
//
// Every /link/unlock call counts as a generated link on AllDebrid, so results
// are cached and concurrent requests for the same link are collapsed (see
// alldebrid_link_cache.go).
func (c *AllDebridClient) UnrestrictLink(ctx context.Context, link string) (*UnrestrictResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("alldebrid API key not configured")
	}

	trimmedLink := strings.TrimSpace(link)
	if trimmedLink == "" {
		return nil, fmt.Errorf("link is required")
	}

	key := allDebridUnlockCacheKey(c.apiKey, trimmedLink)
	if cached, ok := allDebridUnlocks.get(key); ok {
		log.Printf("[alldebrid] reusing cached unlock for %s", trimmedLink)
		return cached, nil
	}

	value, err, _ := allDebridUnlocks.group.Do(key, func() (interface{}, error) {
		// A concurrent caller may have filled the cache while we waited.
		if cached, ok := allDebridUnlocks.get(key); ok {
			return cached, nil
		}
		// Detach from the first caller's cancellation so one aborted request
		// (e.g. a player seek) does not fail every waiter sharing this unlock.
		result, err := c.unlockLink(context.WithoutCancel(ctx), trimmedLink)
		if err != nil {
			return nil, err
		}
		allDebridUnlocks.put(key, result)
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	result := *value.(*UnrestrictResult)
	return &result, nil
}

// unlockLink performs the actual /link/unlock request.
func (c *AllDebridClient) unlockLink(ctx context.Context, trimmedLink string) (*UnrestrictResult, error) {
	endpoint := c.buildURL("/link/unlock")

	formData := url.Values{}
	formData.Set("agent", c.agent)
	formData.Set("link", trimmedLink)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formData.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build unrestrict request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, fmt.Errorf("unrestrict request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("alldebrid authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	var result allDebridResponse[allDebridUnlock]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode unrestrict response: %w (body: %s)", err, string(body))
	}

	if result.Status != "success" {
		errMsg := "unknown error"
		if result.Error != nil {
			errMsg = allDebridErrorText(result.Error.Code, result.Error.Message)
		}
		return nil, fmt.Errorf("unrestrict failed: %s", errMsg)
	}

	// Check if link is delayed (needs processing)
	if result.Data.Delayed > 0 {
		return nil, fmt.Errorf("link is being processed, try again in %d seconds", result.Data.Delayed)
	}

	log.Printf("[alldebrid] unrestricted link: %s -> %s", trimmedLink, result.Data.Link)

	return &UnrestrictResult{
		ID:          result.Data.ID,
		Filename:    result.Data.Filename,
		Filesize:    result.Data.Filesize,
		DownloadURL: result.Data.Link,
	}, nil
}

// CheckInstantAvailability reports that AllDebrid has no non-mutating cache
// lookup endpoint. Cache state is authoritatively returned as `ready` by the
// magnet upload endpoint and is handled by the full add/check/delete probe.
func (c *AllDebridClient) CheckInstantAvailability(_ context.Context, infoHash string) (bool, error) {
	if c.apiKey == "" {
		return false, fmt.Errorf("alldebrid API key not configured")
	}

	normalizedHash := strings.ToLower(strings.TrimSpace(infoHash))
	if normalizedHash == "" {
		return false, fmt.Errorf("info hash is required")
	}

	return false, fmt.Errorf("alldebrid has no non-mutating cache check for %s: %w", normalizedHash, ErrInstantAvailabilityUnsupported)
}

// allDebridErrorText keeps AllDebrid's machine-readable error code (e.g.
// AUTH_USER_BANNED, MUST_BE_PREMIUM) next to its message so account-level
// denials can be recognised by the resolution circuit.
func allDebridErrorText(code, message string) string {
	code = strings.TrimSpace(code)
	message = strings.TrimSpace(message)
	switch {
	case code == "":
		return message
	case message == "":
		return code
	default:
		return message + " (" + code + ")"
	}
}

// useHTTPTransport installs rt (the provider's proxy) for all API calls.
func (c *AllDebridClient) useHTTPTransport(rt http.RoundTripper) {
	c.httpClient = newProviderAPIClient(rt, "AllDebrid")
}
