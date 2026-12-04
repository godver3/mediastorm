package handlers

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"novastream/internal/auth"
	"novastream/services/livelineup"
)

// SetLineups attaches the Live TV lineup service. Without it channels are
// served as the providers list them.
func (h *LiveHandler) SetLineups(service *livelineup.Service) {
	h.lineups = service
}

type liveLineupModeKey struct{}

// withLiveLineupAccessOnly marks a channel lookup as a permission check: the
// lineup then only removes what the profile may not use, so a channel a
// household merely hid can still be tuned, recorded and shown in the guide.
func withLiveLineupAccessOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveLineupModeKey{}, livelineup.ModeAccess)
}

func liveLineupMode(ctx context.Context) livelineup.Mode {
	if mode, ok := ctx.Value(liveLineupModeKey{}).(livelineup.Mode); ok {
		return mode
	}
	return livelineup.ModeFull
}

// lineupView returns the lineup that applies to a channel request made for
// profileID (nil when nothing changes the providers' lists). A request that
// names no profile gets its own household's lineup.
func (h *LiveHandler) lineupView(r *http.Request, profileID string) (*livelineup.View, error) {
	if h.lineups == nil {
		return nil, nil
	}
	profileID = strings.TrimSpace(profileID)
	accountID := liveAccountForProfile(h.usersSvc, profileID)
	if accountID == "" {
		accountID = auth.GetAccountID(r)
	}
	return h.lineups.View(r.Context(), accountID, profileID, liveLineupMode(r.Context()))
}

// liveAccessRestricted reports whether channel permission checks apply:
// sources are assigned to households, or a lineup blocks something.
func (h *LiveHandler) liveAccessRestricted(ctx context.Context, managed bool) (bool, error) {
	if managed || h == nil || h.lineups == nil {
		return managed, nil
	}
	return h.lineups.HasAccessRules(ctx)
}

// applyLiveLineup returns the channels of one source as the lineup shows
// them: blocked and hidden ones removed, names applied, channels reordered
// inside categories that set an order. channels carry provider-local IDs (it
// runs before tagChannelsWithSource) and are never changed in place, since
// the slice can be a shared cache entry.
//
// keepGroups leaves the provider's category names on the channels, for
// callers that match channels against categories chosen from the provider's
// list (sports scopes).
func applyLiveLineup(channels []LiveChannel, source *livelineup.SourceView, keepGroups bool) []LiveChannel {
	if source == nil || len(channels) == 0 {
		return channels
	}
	categories := make(map[string]livelineup.CategoryView)
	// positions lists, per reordered category, where its channels sit in out.
	var positions map[string][]int
	out := make([]LiveChannel, 0, len(channels))
	for _, channel := range channels {
		category, known := categories[channel.Group]
		if !known {
			category = source.Category(channel.Group)
			categories[channel.Group] = category
		}
		if !category.Visible {
			continue
		}
		if category.HasChannelRules() {
			visible, name := category.Channel(channel.ID)
			if !visible {
				continue
			}
			if name != "" {
				channel.Name = name
			}
		}
		if category.Sort != "" {
			if positions == nil {
				positions = make(map[string][]int)
			}
			positions[channel.Group] = append(positions[channel.Group], len(out))
		}
		if !keepGroups {
			channel.Group = category.Name
		}
		out = append(out, channel)
	}
	for group, indexes := range positions {
		reorderLiveChannels(out, indexes, categories[group])
	}
	return out
}

// reorderLiveChannels sorts the channels at indexes among themselves, leaving
// every other channel where it is, so a category whose channels are spread
// through the provider's list keeps its slots.
func reorderLiveChannels(channels []LiveChannel, indexes []int, category livelineup.CategoryView) {
	if len(indexes) < 2 {
		return
	}
	picked := make([]LiveChannel, len(indexes))
	for i, index := range indexes {
		picked[i] = channels[index]
	}
	switch category.Sort {
	case livelineup.SortName:
		sort.SliceStable(picked, func(a, b int) bool {
			return strings.ToLower(picked[a].Name) < strings.ToLower(picked[b].Name)
		})
	case livelineup.SortCustom:
		rank := make(map[string]int, len(category.Order))
		for i, id := range category.Order {
			rank[id] = i
		}
		// Channels the order does not list (new at the provider) follow it.
		position := func(channel LiveChannel) int {
			if r, ok := rank[channel.ID]; ok {
				return r
			}
			return len(rank)
		}
		sort.SliceStable(picked, func(a, b int) bool { return position(picked[a]) < position(picked[b]) })
	}
	for i, index := range indexes {
		channels[index] = picked[i]
	}
}

// sortLiveChannelsByLineup puts channels in the lineup's category order. It
// sorts in place, so channels must not be a shared slice.
func sortLiveChannelsByLineup(channels []LiveChannel, view *livelineup.View) {
	if !view.Ordered() || len(channels) < 2 {
		return
	}
	// A stable counting sort by category rank: this runs on every channel
	// page of lineups with tens of thousands of channels.
	ranks := make([]int, len(channels))
	maxRank := 0
	lastGroup, lastRank := "", -1
	for i, channel := range channels {
		if lastRank < 0 || channel.Group != lastGroup {
			lastGroup, lastRank = channel.Group, view.Rank(channel.Group)
		}
		ranks[i] = lastRank
		maxRank = max(maxRank, lastRank)
	}
	offsets := make([]int, maxRank+2)
	for _, rank := range ranks {
		offsets[rank+1]++
	}
	for rank := 1; rank < len(offsets); rank++ {
		offsets[rank] += offsets[rank-1]
	}
	sorted := make([]LiveChannel, len(channels))
	for i, channel := range channels {
		sorted[offsets[ranks[i]]] = channel
		offsets[ranks[i]]++
	}
	copy(channels, sorted)
}

func sortLiveCategoryNamesByLineup(names []string, view *livelineup.View) {
	if !view.Ordered() || len(names) < 2 {
		return
	}
	sort.SliceStable(names, func(a, b int) bool { return view.Rank(names[a]) < view.Rank(names[b]) })
}
