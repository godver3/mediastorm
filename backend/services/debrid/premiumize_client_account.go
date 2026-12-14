package debrid

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// GetAccountInfo returns Premiumize.me account/subscription information.
func (c *PremiumizeClient) GetAccountInfo(ctx context.Context) (*AccountInfo, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("premiumize API key not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/account/info", nil)
	if err != nil {
		return nil, fmt.Errorf("build account info request: %w", err)
	}
	body, err := c.doRequest(req, "account info")
	if err != nil {
		return nil, err
	}
	var result struct {
		premiumizeEnvelope
		CustomerID   string `json:"customer_id"`
		PremiumUntil *int64 `json:"premium_until"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode account info response: %w", err)
	}

	info := &AccountInfo{Username: result.CustomerID}
	if result.PremiumUntil != nil && *result.PremiumUntil > time.Now().Unix() {
		expiresAt := time.Unix(*result.PremiumUntil, 0)
		info.PremiumActive = true
		info.ExpiresAt = &expiresAt
		info.DaysRemaining = int(time.Until(expiresAt).Hours() / 24)
	}
	return info, nil
}

// useHTTPTransport installs rt (the provider's proxy) for all API calls.
func (c *PremiumizeClient) useHTTPTransport(rt http.RoundTripper) {
	c.httpClient = newProviderAPIClient(rt, "Premiumize")
}
