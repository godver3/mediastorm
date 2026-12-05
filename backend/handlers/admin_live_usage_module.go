package handlers

import (
	"sort"

	"novastream/config"
	"novastream/models"
)

type liveUsageByUserRow struct {
	ProfileID string `json:"profileId"`
	User      string `json:"user"`
	Provider  string `json:"provider"`
	Bucket    string `json:"bucket"`
	Current   int    `json:"current"`
	Max       int    `json:"max"`
	Available int    `json:"available"`
	AtLimit   bool   `json:"atLimit"`
}

type liveUsageBucketRow struct {
	BucketID  string   `json:"bucketId"`
	Label     string   `json:"label"`
	Provider  string   `json:"provider"`
	Users     []string `json:"users"`
	Current   int      `json:"current"`
	Max       int      `json:"max"`
	Available int      `json:"available"`
	AtLimit   bool     `json:"atLimit"`
}

// buildDashboardLiveUsage reports provider slot use per bucket from the same
// counter the tune-in check uses (collectLiveSlots), so the dashboard shows
// what the limit sees: every HLS session, direct relay, pending direct tune and
// recording, across all accounts. Scoping limits which buckets a non-admin
// sees, never how many slots a bucket counts.
func (h *AdminUIHandler) buildDashboardLiveUsage(isAdmin bool, scopedUsers []models.User, allowedProfileIDs map[string]bool) (LiveUsageSummary, []liveUsageByUserRow, []liveUsageBucketRow) {
	settings := config.Settings{}
	if h.configManager != nil {
		if loaded, err := h.configManager.Load(); err == nil {
			settings = loaded
		}
	}
	var users UsersProvider
	if h.usersService != nil {
		users = h.usersService
	}
	var userSettings LiveUserSettingsProvider
	if h.userSettingsService != nil {
		userSettings = h.userSettingsService
	}

	targetByProfile := map[string][]liveStreamTarget{}
	bucketUsers := map[string][]string{}
	bucketTarget := map[string]liveStreamTarget{}
	for _, user := range scopedUsers {
		targets := liveTargetsForProfile(settings, users, userSettings, user.ID)
		targetByProfile[user.ID] = targets
		for _, target := range targets {
			bucketUsers[target.BucketKey] = append(bucketUsers[target.BucketKey], user.Name)
			// One bucket is one provider connection pool; when profiles resolve it
			// to different limits the strictest applies.
			existing, ok := bucketTarget[target.BucketKey]
			if !ok || (target.MaxStreams > 0 && (existing.MaxStreams == 0 || target.MaxStreams < existing.MaxStreams)) {
				bucketTarget[target.BucketKey] = target
			}
		}
	}

	var resolver liveRecordingResolver
	if h.configManager != nil {
		resolver = newLiveRecordingResolver(h.configManager, users, userSettings)
	}
	bucketCurrent := map[string]int{}
	bucketProvider := map[string]string{}
	for _, slot := range collectLiveSlots(h.hlsManager, resolver) {
		bucketCurrent[slot.BucketKey]++
		bucketProvider[slot.BucketKey] = slot.Provider
	}

	byUser := make([]liveUsageByUserRow, 0, len(scopedUsers))
	for _, user := range scopedUsers {
		// A profile with no allowed source has no Live TV, so it gets no rows.
		for _, target := range targetByProfile[user.ID] {
			limit := bucketTarget[target.BucketKey]
			usage := liveUsageSummaryFor(limit, bucketCurrent[target.BucketKey])
			byUser = append(byUser, liveUsageByUserRow{
				ProfileID: user.ID,
				User:      user.Name,
				Provider:  target.Provider,
				Bucket:    target.BucketName,
				Current:   usage.CurrentStreams,
				Max:       usage.MaxStreams,
				Available: usage.AvailableStreams,
				AtLimit:   usage.AtLimit,
			})
		}
	}

	bucketIDs := map[string]bool{}
	for bucketID := range bucketTarget {
		bucketIDs[bucketID] = true
	}
	if isAdmin {
		// Admins also see buckets in use that no listed profile resolves to.
		for bucketID := range bucketCurrent {
			bucketIDs[bucketID] = true
		}
	}

	bucketRows := make([]liveUsageBucketRow, 0, len(bucketIDs))
	for bucketID := range bucketIDs {
		target, ok := bucketTarget[bucketID]
		if !ok {
			target = liveStreamTarget{Provider: bucketProvider[bucketID], BucketKey: bucketID, BucketName: sharedLiveBucketLabel(bucketProvider[bucketID])}
		}
		usage := liveUsageSummaryFor(target, bucketCurrent[bucketID])
		users := append([]string(nil), bucketUsers[bucketID]...)
		sort.Strings(users)
		bucketRows = append(bucketRows, liveUsageBucketRow{
			BucketID:  bucketID,
			Label:     target.BucketName,
			Provider:  usage.Provider,
			Users:     users,
			Current:   usage.CurrentStreams,
			Max:       usage.MaxStreams,
			Available: usage.AvailableStreams,
			AtLimit:   usage.AtLimit,
		})
	}

	sort.Slice(byUser, func(i, j int) bool {
		if byUser[i].User == byUser[j].User {
			return byUser[i].ProfileID < byUser[j].ProfileID
		}
		return byUser[i].User < byUser[j].User
	})
	sort.Slice(bucketRows, func(i, j int) bool {
		if bucketRows[i].Label == bucketRows[j].Label {
			return bucketRows[i].BucketID < bucketRows[j].BucketID
		}
		return bucketRows[i].Label < bucketRows[j].Label
	})

	return summarizeLiveBuckets(bucketRows), byUser, bucketRows
}

func sharedLiveBucketLabel(provider string) string {
	switch provider {
	case "xtream":
		return "XTREAM shared"
	case "stremio":
		return "Stremio shared"
	case "stalker":
		return "Stalker shared"
	default:
		return "M3U shared"
	}
}

// summarizeLiveBuckets headlines the bucket under most pressure (at its limit,
// else the fullest limited bucket, else the busiest) and lists every bucket.
func summarizeLiveBuckets(rows []liveUsageBucketRow) LiveUsageSummary {
	summary := LiveUsageSummary{Provider: "m3u", Providers: []LiveProviderUsageEntry{}}
	if len(rows) == 0 {
		return summary
	}
	pressure := func(row liveUsageBucketRow) float64 {
		if row.Max > 0 {
			return float64(row.Current) / float64(row.Max)
		}
		return -1 / float64(row.Current+1)
	}
	headline := rows[0]
	for _, row := range rows[1:] {
		if pressure(row) > pressure(headline) {
			headline = row
		}
	}
	summary.Provider = headline.Provider
	summary.CurrentStreams = headline.Current
	summary.MaxStreams = headline.Max
	summary.AvailableStreams = headline.Available
	summary.AtLimit = headline.AtLimit
	for _, row := range rows {
		summary.Providers = append(summary.Providers, LiveProviderUsageEntry{
			Provider: row.Provider, Current: row.Current, Max: row.Max, Available: row.Available, AtLimit: row.AtLimit,
		})
	}
	return summary
}

type vodAccountUsageRow struct {
	AccountID   string   `json:"accountId"`
	AccountName string   `json:"accountName"`
	Profiles    []string `json:"profiles"`
	Current     int      `json:"current"`
	Max         int      `json:"max"`
	Available   int      `json:"available"`
	AtLimit     bool     `json:"atLimit"`
}

// buildVODStreamUsage builds VOD stream-limit rows for the dashboard: one per
// account with a limit and one per profile with its own limit. Counts come
// from the StreamTracker's slot counter, the one the limit check uses.
func (h *AdminUIHandler) buildVODStreamUsage(isAdmin bool, scopedUsers []models.User, allowedProfileIDs map[string]bool) []vodAccountUsageRow {
	tracker := GetStreamTracker()
	accountProfiles := map[string][]string{}
	for _, u := range scopedUsers {
		if !isAdmin && !allowedProfileIDs[u.ID] {
			continue
		}
		accountProfiles[u.AccountID] = append(accountProfiles[u.AccountID], u.Name)
	}

	var rows []vodAccountUsageRow
	if h.accountsService != nil {
		for _, acc := range h.accountsService.List() {
			if acc.MaxStreams <= 0 {
				continue
			}
			if _, hasScopedProfiles := accountProfiles[acc.ID]; !hasScopedProfiles && !isAdmin {
				continue
			}
			profiles := append([]string(nil), accountProfiles[acc.ID]...)
			sort.Strings(profiles)
			rows = append(rows, vodUsageRow(acc.ID, acc.Username, profiles, tracker.CountForAccount(acc.ID), acc.MaxStreams))
		}
	}

	if h.userSettingsService != nil {
		for _, u := range scopedUsers {
			if !isAdmin && !allowedProfileIDs[u.ID] {
				continue
			}
			settings, err := h.userSettingsService.Get(u.ID)
			if err != nil || settings == nil || settings.Playback.MaxConcurrentStreams == nil || *settings.Playback.MaxConcurrentStreams <= 0 {
				continue
			}
			limit := *settings.Playback.MaxConcurrentStreams
			rows = append(rows, vodUsageRow("profile:"+u.ID, u.Name+" (profile)", []string{u.Name}, tracker.CountForProfile(u.ID), limit))
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		return rows[i].AccountName < rows[j].AccountName
	})
	return rows
}

func vodUsageRow(id, name string, profiles []string, current, limit int) vodAccountUsageRow {
	return vodAccountUsageRow{
		AccountID:   id,
		AccountName: name,
		Profiles:    profiles,
		Current:     current,
		Max:         limit,
		Available:   max(limit-current, 0),
		AtLimit:     current >= limit,
	}
}
