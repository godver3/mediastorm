package config

import (
	"strings"
)

func (ld *settingsLoad) backfillServiceDefaults() (done bool) {
	if ld.s.Import.RarMaxWorkers == 0 {
		ld.s.Import.RarMaxWorkers = 40
	}
	if ld.s.Import.RarMaxCacheSizeMB == 0 {
		ld.s.Import.RarMaxCacheSizeMB = 128
	}
	if ld.s.Import.RarMaxMemoryGB == 0 {
		ld.s.Import.RarMaxMemoryGB = 8
	}
	if ld.s.Import.UsenetMaxConcurrentFileParsers == 0 {
		ld.s.Import.UsenetMaxConcurrentFileParsers = 16
	}
	if ld.s.Import.UsenetParserShareDivisor == 0 {
		ld.s.Import.UsenetParserShareDivisor = 4
	}

	// Backfill SABnzbd settings
	if ld.s.SABnzbd.Enabled == nil {
		sabnzbdEnabled := false
		ld.s.SABnzbd.Enabled = &sabnzbdEnabled
	}
	ld.s.UsenetEngines = normalizeEnabledUsenetEngines(backfillUsenetEngineDefaults(ld.s.UsenetEngines))
	if strings.EqualFold(strings.TrimSpace(ld.s.UsenetPool.LoadMode), UsenetLoadModeBalanced) {
		ld.s.UsenetPool.LoadMode = UsenetLoadModeBalanced
	} else {
		ld.s.UsenetPool.LoadMode = UsenetLoadModeFill
	}

	// Backfill Live settings
	if ld.s.Live.PlaylistCacheTTLHours == 0 {
		ld.s.Live.PlaylistCacheTTLHours = 24
	}
	if ld.s.Live.MaxStreams < 0 {
		ld.s.Live.MaxStreams = 0
	}
	// Backfill Mode to "m3u" for backward compatibility
	if ld.s.Live.Mode == "" {
		ld.s.Live.Mode = "m3u"
	}
	// Backfill EPG settings
	if ld.s.Live.EPG.RefreshIntervalHours == 0 {
		ld.s.Live.EPG.RefreshIntervalHours = 12
	}
	if ld.s.Live.EPG.RetentionDays == 0 {
		ld.s.Live.EPG.RetentionDays = 7
	}

	// Backfill Indexers: migrate torznab to newznab (usenet indexers use newznab)
	for i := range ld.s.Indexers {
		if strings.ToLower(ld.s.Indexers[i].Type) == "torznab" {
			ld.s.Indexers[i].Type = "newznab"
		}
	}

	// Backfill TorrentScrapers if empty
	if len(ld.s.TorrentScrapers) == 0 {
		ld.s.TorrentScrapers = []TorrentScraperConfig{
			{Name: "Torrentio", Type: "torrentio", Enabled: true, Options: "sort=qualitysize|qualityfilter=480p,scr,cam"},
		}
	}

	// Backfill HomeShelves and add newly introduced built-in shelves.
	if shelves, changed := EnsureDefaultHomeShelves(ld.s.HomeShelves.Shelves); changed {
		ld.s.HomeShelves.Shelves = shelves
	}
	MigrateLibraryShelfConfigs(ld.s.HomeShelves.Shelves)

	// Backfill shelf type for mdblist shelves missing the type field (legacy data)
	for i := range ld.s.HomeShelves.Shelves {
		if ld.s.HomeShelves.Shelves[i].Type == "" && strings.HasPrefix(ld.s.HomeShelves.Shelves[i].ID, "mdblist-") {
			ld.s.HomeShelves.Shelves[i].Type = "mdblist"
		}
	}

	// Migrate trending shelves to hideUnreleased=false (curated lists handle this now)
	for i := range ld.s.HomeShelves.Shelves {
		id := ld.s.HomeShelves.Shelves[i].ID
		if id == "trending-movies" || id == "trending-tv" {
			ld.s.HomeShelves.Shelves[i].HideUnreleased = false
		}
	}

	// Preserve the legacy default for existing settings files that predate this field.
	if ld.s.HomeShelves.ExploreCardPosition == "" {
		ld.s.HomeShelves.ExploreCardPosition = ExploreCardPositionFront
	}

	// Backfill ItemCap if empty or invalid (default to 20)
	if ld.s.HomeShelves.ItemCap <= 0 {
		ld.s.HomeShelves.ItemCap = 20
	}
	if ld.s.HomeShelves.HomeShelfFocusModel != "center" && ld.s.HomeShelves.HomeShelfFocusModel != "right" {
		ld.s.HomeShelves.HomeShelfFocusModel = "left"
	}
	if ld.s.HomeShelves.PopularOnServerWindowDays < 7 || ld.s.HomeShelves.PopularOnServerWindowDays > 365 {
		ld.s.HomeShelves.PopularOnServerWindowDays = 90
	}
	if ld.s.HomeShelves.RecentlyWatchedCapPerProfile < 1 || ld.s.HomeShelves.RecentlyWatchedCapPerProfile > 20 {
		ld.s.HomeShelves.RecentlyWatchedCapPerProfile = 3
	}
	if ld.s.HomeShelves.HomeShelfScale <= 0 {
		ld.s.HomeShelves.HomeShelfScale = 1.0
	} else if ld.s.HomeShelves.HomeShelfScale < 0.5 {
		ld.s.HomeShelves.HomeShelfScale = 0.5
	} else if ld.s.HomeShelves.HomeShelfScale > 1.0 {
		ld.s.HomeShelves.HomeShelfScale = 1.0
	}
	if ld.s.HomeShelves.HomeHeroScale <= 0 {
		ld.s.HomeShelves.HomeHeroScale = 1.0
	} else if ld.s.HomeShelves.HomeHeroScale < 0.5 {
		ld.s.HomeShelves.HomeHeroScale = 0.5
	} else if ld.s.HomeShelves.HomeHeroScale > 1.0 {
		ld.s.HomeShelves.HomeHeroScale = 1.0
	}

	// Backfill Filtering settings
	if !isValidUnknownTrackPolicy(ld.s.Filtering.UnknownTrackPolicy) {
		ld.s.Filtering.UnknownTrackPolicy = UnknownTrackPolicyNone
	}

	// Backfill Ranking criteria: add any new criteria that were introduced after the user saved settings
	if len(ld.s.Ranking.Criteria) > 0 {
		existing := make(map[RankingCriterionID]struct{}, len(ld.s.Ranking.Criteria))
		for _, c := range ld.s.Ranking.Criteria {
			existing[c.ID] = struct{}{}
		}
		for _, def := range DefaultRankingCriteria() {
			if _, ok := existing[def.ID]; !ok {
				// Insert at default order, shifting existing criteria down if needed
				for i := range ld.s.Ranking.Criteria {
					if ld.s.Ranking.Criteria[i].Order >= def.Order {
						ld.s.Ranking.Criteria[i].Order++
					}
				}
				ld.s.Ranking.Criteria = append(ld.s.Ranking.Criteria, def)
			}
		}
	}

	// Backfill Display settings
	if len(ld.s.Display.BadgeVisibility) == 0 {
		ld.s.Display.BadgeVisibility = []string{"watchProgress"}
	}
	if len(ld.s.Display.NavigationTabVisibility) == 0 {
		ld.s.Display.NavigationTabVisibility = []string{"home", "watchlist", "search", "lists", "profiles", "settings"}
	}
	if ld.s.Display.WatchStateIconStyle == "" {
		ld.s.Display.WatchStateIconStyle = "colored"
	}
	if len(ld.s.Display.SimpleModeHomeShelves) == 0 {
		ld.s.Display.SimpleModeHomeShelves = DefaultSimpleModeHomeShelfIDs()
	}
	ld.s.Display.CleanPosters = true

	// Backfill Log settings
	if strings.TrimSpace(ld.s.Log.File) == "" {
		ld.s.Log.File = "cache/logs/backend.log"
	}
	if ld.s.Log.MaxSize == 0 {
		ld.s.Log.MaxSize = 50
	}
	if ld.s.Log.MaxBackups == 0 {
		ld.s.Log.MaxBackups = 3
	}
	if ld.s.Log.MaxAge == 0 {
		ld.s.Log.MaxAge = 7
	}

	// Backfill ScheduledTasks settings
	if ld.s.ScheduledTasks.CheckIntervalSeconds == 0 {
		ld.s.ScheduledTasks.CheckIntervalSeconds = 60
	}
	if ld.s.ScheduledTasks.Tasks == nil {
		ld.s.ScheduledTasks.Tasks = []ScheduledTask{}
	}
	// Note: Auto-creation of EPG and playlist refresh tasks is handled in
	// handlers/settings.go PutSettings() when features are enabled, not here.
	// This prevents tasks from being recreated after user manually deletes them.

	// Backfill Ranking settings
	if len(ld.s.Ranking.Criteria) == 0 {
		ld.s.Ranking.Criteria = DefaultRankingCriteria()
	}

	// Legacy AltMount configuration is ignored going forward.
	ld.s.AltMount = nil

	// Migrate legacy Trakt settings to new Accounts array
	if ld.s.Trakt.ClientID != "" && len(ld.s.Trakt.Accounts) == 0 {
		// Generate a deterministic ID for the migrated account
		migratedAccount := TraktAccount{
			ID:                "migrated-default",
			Name:              ld.s.Trakt.Username,
			ClientID:          ld.s.Trakt.ClientID,
			ClientSecret:      ld.s.Trakt.ClientSecret,
			AccessToken:       ld.s.Trakt.AccessToken,
			RefreshToken:      ld.s.Trakt.RefreshToken,
			ExpiresAt:         ld.s.Trakt.ExpiresAt,
			Username:          ld.s.Trakt.Username,
			ScrobblingEnabled: ld.s.Trakt.ScrobblingEnabled,
		}
		if migratedAccount.Name == "" {
			migratedAccount.Name = "Default Trakt Account"
		}
		ld.s.Trakt.Accounts = []TraktAccount{migratedAccount}
		// Clear legacy fields after migration
		ld.s.Trakt.ClientID = ""
		ld.s.Trakt.ClientSecret = ""
		ld.s.Trakt.AccessToken = ""
		ld.s.Trakt.RefreshToken = ""
		ld.s.Trakt.ExpiresAt = 0
		ld.s.Trakt.Username = ""
		ld.s.Trakt.ScrobblingEnabled = false
	}

	// Ensure the global MDBList API key (used for ratings) is available as an account
	// so it can be linked to profiles for scrobbling without re-entering it.
	if ld.s.MDBList.APIKey != "" {
		keyExists := false
		for _, acc := range ld.s.MDBList.Accounts {
			if acc.APIKey == ld.s.MDBList.APIKey {
				keyExists = true
				break
			}
		}
		if !keyExists {
			ld.s.MDBList.Accounts = append(ld.s.MDBList.Accounts, MDBListAccount{
				ID:     "ratings-key",
				Name:   "MDBList (Ratings Key)",
				APIKey: ld.s.MDBList.APIKey,
			})
		}
	}

	ld.ret0, ld.ret1 = ld.s, nil
	return true
}
