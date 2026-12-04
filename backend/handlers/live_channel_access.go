package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"novastream/config"
	"novastream/internal/auth"
)

// liveLineupBlocker is implemented by the Live TV handler: it reports whether
// any lineup blocks categories or channels for some household.
type liveLineupBlocker interface {
	lineupBlocksChannels(ctx context.Context) (bool, error)
}

func (h *LiveHandler) lineupBlocksChannels(ctx context.Context) (bool, error) {
	return h.liveAccessRestricted(ctx, false)
}

// liveAccountPolicyEnabled reports whether a channel has to be in the
// profile's own catalog before it may be used: sources are assigned to
// households, or a lineup blocks channels.
func liveAccountPolicyEnabled(ctx context.Context, manager *config.Manager, provider any) (bool, error) {
	if manager != nil {
		settings, err := manager.Load()
		if err != nil {
			return false, err
		}
		if config.LiveAccountsManaged(settings.Live) {
			return true, nil
		}
	}
	if blocker, ok := provider.(liveLineupBlocker); ok && blocker != nil {
		return blocker.lineupBlocksChannels(ctx)
	}
	return false, nil
}

func visibleLiveChannels(r *http.Request, provider LiveChannelProvider, profileID string) ([]LiveChannel, error) {
	if provider == nil || strings.TrimSpace(profileID) == "" {
		return nil, errors.New("profile channel access unavailable")
	}
	// A permission check: channels the household only hid stay usable.
	request := r.Clone(withLiveLineupAccessOnly(r.Context()))
	request.Method = http.MethodGet
	request.Body = nil
	request.GetBody = nil
	u := *r.URL
	u.RawQuery = url.Values{"profileId": {profileID}}.Encode()
	request.URL = &u
	return provider.FetchFilteredChannelsForRequest(request)
}

func liveChannelMatches(channel LiveChannel, id string) bool {
	return id != "" && (id == channel.ID || id == channel.TvgID || id == channel.TvgName || id == channel.Name)
}

func filterEPGChannelIDs(r *http.Request, manager *config.Manager, provider LiveChannelProvider, ids []string) ([]string, error) {
	enabled, err := liveAccountPolicyEnabled(r.Context(), manager, provider)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return ids, nil
	}
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if profileID == "" && auth.IsMaster(r) {
		return ids, nil
	}
	channels, err := visibleLiveChannels(r, provider, profileID)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool)
	for _, channel := range channels {
		for _, id := range []string{channel.ID, channel.TvgID, channel.TvgName, channel.Name} {
			if id != "" {
				allowed[id] = true
			}
		}
	}
	// Channels the profile cannot see are dropped; none left is an empty
	// guide, not an error. Single-channel routes treat an empty result as 404.
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if allowed[strings.TrimSpace(id)] {
			result = append(result, id)
		}
	}
	return result, nil
}
