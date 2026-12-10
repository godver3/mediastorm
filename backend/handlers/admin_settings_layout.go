package handlers

// The settings page layout: where each setting is shown. It is presentation
// only. A field keeps its storage path (section.field) wherever it appears, so
// moving a setting here never changes saved settings, the API or the apps.
//
// A panel item is either a whole section (lists like debrid services, sections
// with their own editors, or a section shown as-is) or a group of field paths.
// TestSettingsLayoutPlacesEveryVisibleSettingOnce keeps this in step with
// SettingsSchema.

// SettingsLayoutItem is one block inside a panel.
type SettingsLayoutItem struct {
	Section     string   `json:"section,omitempty"`
	Group       string   `json:"group,omitempty"`
	Description string   `json:"description,omitempty"`
	Fields      []string `json:"fields,omitempty"`
	// Children shows the child sections of this section (sub-lists such as
	// per-service filtering or ranking criteria) without the section's own
	// fields, so those fields can be placed in groups elsewhere.
	Children string `json:"children,omitempty"`
	// Extra names a page-rendered helper shown above the group's fields.
	Extra string `json:"extra,omitempty"`
}

// SettingsLayoutPanel is one card on a category page.
type SettingsLayoutPanel struct {
	ID          string               `json:"id"`
	Label       string               `json:"label"`
	Description string               `json:"description,omitempty"`
	Items       []SettingsLayoutItem `json:"items"`
}

// SettingsLayoutCategory is one tab of the settings page.
type SettingsLayoutCategory struct {
	ID          string                `json:"id"`
	Label       string                `json:"label"`
	Description string                `json:"description"`
	Panels      []SettingsLayoutPanel `json:"panels"`
}

func layoutSection(key string) SettingsLayoutItem { return SettingsLayoutItem{Section: key} }

func layoutChildren(key string) SettingsLayoutItem { return SettingsLayoutItem{Children: key} }

func describedGroup(label, description string, fields ...string) SettingsLayoutItem {
	return SettingsLayoutItem{Group: label, Description: description, Fields: fields}
}

func layoutGroup(label string, fields ...string) SettingsLayoutItem {
	return SettingsLayoutItem{Group: label, Fields: fields}
}

// filteringTermsNote explains term matching above the release-name term fields.
const filteringTermsNote = `<strong>Regex format:</strong> Plain text performs a case-insensitive substring match. To use a regex, wrap the complete pattern in forward slashes, for example <code>/\bREMUX\b/</code>. Do not add JavaScript flags such as <code>/pattern/i</code>; matching is already case-insensitive. Preferred-term weights are set with the weight control.`

// SettingsLayout is the order and grouping of the settings page.
var SettingsLayout = []SettingsLayoutCategory{
	{
		ID: "sources", Label: "Sources",
		Description: "Debrid services, Usenet and torrent sources that streams come from.",
		Panels: []SettingsLayoutPanel{
			{ID: "debrid", Label: "Debrid services", Description: "Real-Debrid, TorBox, AllDebrid, Debrid-Link, Premiumize and Torrin accounts.", Items: []SettingsLayoutItem{layoutSection("debridProviders")}},
			{ID: "usenet", Label: "Usenet", Description: "Servers, indexers and download apps.", Items: []SettingsLayoutItem{
				layoutSection("indexers"), layoutSection("usenet"), layoutSection("usenetStealth"), layoutSection("usenetPool"), layoutSection("usenetEngines"),
			}},
			{ID: "torrent", Label: "Torrent & addon sources", Description: "Torrent indexers and streaming addons.", Items: []SettingsLayoutItem{layoutSection("torrentScrapers")}},
		},
	},
	{
		ID: "search", Label: "Finding streams",
		Description: "How sources are searched, which results are kept, adaptive caps and the order they are tried in.",
		Panels: []SettingsLayoutPanel{
			{ID: "searching", Label: "Searching", Description: "How sources are searched and resolved.", Items: []SettingsLayoutItem{
				layoutGroup("Resolving",
					"streaming.serviceMode", "streaming.resolveFirstReadySource",
					"streaming.resolutionEndRaceEarly", "streaming.resolutionSettleWindowMs"),
				layoutGroup("Limits & timeouts",
					"streaming.indexerTimeoutSec", "streaming.usenetResolutionTimeoutSec", "streaming.healthCheckTimeoutSec",
					"streaming.maxAlternateTitleSearches", "streaming.maxDailyUsenetQueries", "streaming.nzbDownloadBudget"),
			}},
			{ID: "quality", Label: "Result quality", Description: "Size, resolution, HDR and release-name rules.", Items: []SettingsLayoutItem{
				{Extra: "filteringPresets", Fields: []string{
					"filtering.maxResolution", "filtering.maxSizeMovieGb", "filtering.maxSizeEpisodeGb", "filtering.hdrDvPolicy",
					"filtering.unknownTrackPolicy", "playback.maxResultsPerResolution",
				}},
				describedGroup("Release-name terms", filteringTermsNote,
					"filtering.requiredTerms", "filtering.filterOutTerms", "filtering.preferredTerms",
					"filtering.nonPreferredTerms", "filtering.downloadPreferredTerms"),
				layoutGroup("Per-service filtering",
					"filtering.realDebridRestrictedTermsFilterEnabled", "display.bypassFilteringForAioStreamsOnly",
					"filtering.splitByService"),
				layoutChildren("filtering"),
			}},
			{ID: "adaptive", Label: "Adaptive playback", Description: "Caps result size and HDR to what each device and connection can play.", Items: []SettingsLayoutItem{
				layoutGroup("", "filtering.adaptivePlaybackEnabled", "filtering.adaptiveTargetBufferFactor"),
			}},
			{ID: "order", Label: "Result order", Description: "How kept results are ranked.", Items: []SettingsLayoutItem{
				layoutGroup("",
					"ranking.newestReleaseFirst", "ranking.preferSameRelease",
					"filtering.servicePriority", "filtering.preferredScraper"),
				layoutGroup("Ranking criteria", "ranking.splitByService"),
				layoutChildren("ranking"),
			}},
			{ID: "anime", Label: "Anime", Items: []SettingsLayoutItem{layoutSection("animeFiltering")}},
		},
	},
	{
		ID: "playback", Label: "Playback",
		Description: "The player, audio, skipping, credits, how playback starts and watch history.",
		Panels: []SettingsLayoutPanel{
			{ID: "player", Label: "Player", Items: []SettingsLayoutItem{
				layoutGroup("",
					"playback.preferredPlayer", "playback.matchFrameRate",
					"playback.pauseWhenAppInactive", "clientUI.playerBackgroundAudio"),
				layoutGroup("Audio & track languages",
					"playback.preferredAudioLanguage", "playback.allowedTrackLanguages", "playback.forceAacTranscoding"),
				layoutGroup("Skip & resume",
					"playback.seekForwardSeconds", "playback.seekBackwardSeconds",
					"playback.rewindOnResumeFromPause", "playback.rewindOnPlaybackStart"),
				layoutGroup("Credits", "playback.creditsDetectionEnabled", "playback.creditsAutoSkip"),
			}},
			{ID: "starting", Label: "Starting playback", Description: "What happens between choosing a title and the first frame.", Items: []SettingsLayoutItem{
				layoutGroup("", "playback.disablePrequeue", "playback.streamMigrationEnabled", "clientUI.autoSwitchSources", "playback.maxConcurrentStreams"),
				layoutGroup("Pre-roll",
					"playback.prerollMode", "playback.prerollAssetId", "playback.prerollMediaScope", "playback.prerollSkipIfPrequeueReady"),
			}},
			{ID: "sync", Label: "History & watchlist", Description: "Trakt and Simkl accounts are on the Integrations page.", Items: []SettingsLayoutItem{
				layoutGroup("", "playback.scrobbleStartDelaySeconds", "playback.watchlistAutoRemoveMovies", "playback.watchlistAutoRemoveShows",
					"clientUI.downloadsDeleteWatched"),
			}},
		},
	},
	{
		ID: "subtitles", Label: "Subtitles",
		Description: "Subtitle language, look and the services subtitles are downloaded from.",
		Panels: []SettingsLayoutPanel{
			{ID: "subtitle-language", Label: "Language", Items: []SettingsLayoutItem{
				layoutGroup("", "playback.preferredSubtitleLanguage", "playback.preferredSubtitleMode", "playback.liveClosedCaptionExtraction"),
			}},
			{ID: "subtitle-look", Label: "Appearance", Items: []SettingsLayoutItem{
				layoutGroup("Text",
					"playback.subtitleSize", "playback.subtitleFont", "playback.subtitleBold",
					"playback.subtitleColor", "playback.subtitleOpacity", "playback.subtitleUseCropDetectPosition"),
				layoutGroup("Outline", "playback.subtitleOutlineEnabled", "playback.subtitleOutlineColor", "playback.subtitleOutlineWeight"),
				layoutGroup("Background", "playback.subtitleBackgroundEnabled", "playback.subtitleBackgroundColor", "playback.subtitleBackgroundOpacity"),
			}},
			{ID: "subtitle-services", Label: "Subtitle services", Description: "OpenSubtitles, SubDL and SubSource accounts.", Items: []SettingsLayoutItem{layoutSection("subtitles")}},
		},
	},
	{
		ID: "live", Label: "Live TV",
		Description: "Live TV sources, the guide and live playback.",
		Panels: []SettingsLayoutPanel{
			{ID: "live-sources", Label: "Sources", Description: "IPTV, HDHomeRun and other live sources.", Items: []SettingsLayoutItem{layoutSection("live.sources"), layoutSection("liveTV.sources")}},
			{ID: "live-guide", Label: "Guide", Items: []SettingsLayoutItem{
				layoutGroup("", "clientUI.liveGuidePreview", "clientUI.liveGuideModeTV", "clientUI.liveGuideModeMobile"),
			}},
			{ID: "live-recording", Label: "Pause & recordings", Items: []SettingsLayoutItem{
				layoutGroup("", "live.timeshiftMinutes"),
				layoutGroup("Commercial detection", "live.comskip.enabled", "live.comskip.path", "live.comskip.iniPath"),
				layoutGroup("Storage", "live.recordingStorage.defaultKeep.mode", "live.recordingStorage.defaultKeep.n",
					"live.recordingStorage.maxSizeGb", "live.recordingStorage.minFreeGb"),
			}},
		},
	},
	{
		ID: "apps", Label: "Apps",
		Description: "What the apps look like: home, cards, details pages, navigation, theme and branding.",
		Panels: []SettingsLayoutPanel{
			{ID: "home", Label: "Home screen", Items: []SettingsLayoutItem{
				layoutGroup("",
					"homeShelves.exploreCardPosition", "homeShelves.itemCap", "homeShelves.discoveryRows", "homeShelves.excludeUpcomingFromContinue",
					"homeShelves.homeShelfFocusModel", "homeShelves.homeShelfScale"),
				layoutGroup("Home view",
					"clientUI.defaultHomeViewId", "clientUI.viewSwitcher", "clientUI.peekNextRow", "clientUI.shelfTransition",
					"display.simpleMode", "display.simpleModeHomeShelves"),
				layoutGroup("Top shelf",
					"homeShelves.mobileTopShelfMode", "homeShelves.mobileTopShelfSourceId",
					"homeShelves.tvTopShelfMode", "homeShelves.tvTopShelfSourceId"),
				layoutChildren("homeShelves"),
				layoutGroup("Hero",
					"homeShelves.homeHeroScale", "clientUI.homeLogoScale", "clientUI.heroTextSize", "display.enableHeroArtPanning",
					"display.enableHeroArtRotation", "display.hideContinueWatchingHeroMetadata"),
			}},
			{ID: "cards", Label: "Cards & badges", Items: []SettingsLayoutItem{
				layoutGroup("Cards",
					"clientUI.cardText", "clientUI.gridCardSize", "clientUI.expandedCardInfo", "clientUI.animateExpansion",
					"homeShelves.disableTvLandscapeCardExpansion", "clientUI.focusedInfo", "display.disableTvHomeCardDimming", "display.showSeriesBackdropForMissingEpisodeArt"),
				layoutGroup("Badges",
					"display.badgeVisibility", "display.watchStateIconStyle", "display.showParsedBadges", "display.showStreamSourceInfo"),
				layoutGroup("Spoilers",
					"display.blurUnwatchedEpisodeThumbnails", "display.blurUnwatchedEpisodeThumbnailsIncludeCurrent",
					"display.blurUnwatchedEpisodeOverviews", "display.blurUnwatchedEpisodeOverviewsIncludeCurrent",
					"clientUI.sportsSpoilerMode"),
			}},
			{ID: "details", Label: "Details page", Items: []SettingsLayoutItem{
				layoutGroup("",
					"clientUI.detailsLogoScale", "clientUI.detailsButtonsInMore", "clientUI.detailsQualityToRow",
					"display.moveDetailsRatingsToMetadata", "display.hideDetailsPoster",
					"display.showDetailsPrequeueFilename", "display.showDetailsSelectedTracks", "playback.autoPlayTrailersTV"),
			}},
			{ID: "navigation", Label: "General", Description: "Navigation, language and theme.", Items: []SettingsLayoutItem{
				layoutGroup("",
					"clientUI.menuStyle", "clientUI.navigationTabOrder", "display.navigationTabVisibility", "display.hideTvDrawerRail",
					"clientUI.showClock", "display.enableAnimations", "display.appLanguage"),
				layoutGroup("Theme",
					"display.appearance.fontScale", "display.appearance.accentColor", "display.appearance.textColor",
					"display.appearance.secondaryTextColor", "display.appearance.backgroundColor", "display.appearance.modalBackgroundColor",
					"display.appearance.buttonStyle", "display.appearance.buttonRadius", "display.appearance.highContrast",
					"display.appearance.reduceOverlays"),
			}},
			{ID: "content", Label: "Content & lists", Items: []SettingsLayoutItem{
				layoutGroup("",
					"display.hideWatched", "display.includeUnreleasedMoviesInLists", "display.includeUnreleasedShowsInLists",
					"display.includeUnreleasedMoviesInSearch", "display.includeUnreleasedShowsInSearch", "metadata.allowAdultSearch",
					"clientUI.mobileListsKind", "clientUI.mobileFilmographySort"),
			}},
			{ID: "branding", Label: "Branding", Description: "Images used across TV, mobile, loading and web.", Items: []SettingsLayoutItem{
				layoutGroup("",
					"display.branding.wizard",
					"display.branding.homeTvImageUrl", "display.branding.homeTvImageUpload",
					"display.branding.homeMobileLogoUrl", "display.branding.homeMobileLogoUpload",
					"display.branding.settingsTvImageUrl", "display.branding.settingsTvImageUpload",
					"display.branding.webIconUrl", "display.branding.webIconUpload",
					"display.branding.loadingLogoUrl", "display.branding.loadingLogoUpload"),
			}},
		},
	},
	{
		ID: "metadata", Label: "Metadata",
		Description: "Movie and show information, AI search and ratings.",
		Panels: []SettingsLayoutPanel{
			{ID: "info", Label: "Movie & show information", Description: "TMDB, TVDB and languages.", Items: []SettingsLayoutItem{
				{Extra: "metadataTest", Fields: []string{
					"metadata.tmdbApiKey", "metadata.tvdbApiKey", "metadata.language", "metadata.primaryLanguage",
				}},
			}},
			{ID: "ai", Label: "AI search", Description: "Natural-language search.", Items: []SettingsLayoutItem{
				layoutGroup("", "metadata.aiProvider", "metadata.aiApiKey", "metadata.aiModel", "metadata.aiBaseUrl"),
			}},
			{ID: "ratings", Label: "Ratings (MDBList)", Items: []SettingsLayoutItem{layoutSection("mdblist")}},
		},
	},
	{
		ID: "server", Label: "Server",
		Description: "Addresses, security and sharing, the web player, media tools and network discovery.",
		Panels: []SettingsLayoutPanel{
			{ID: "address", Label: "Server address", Items: []SettingsLayoutItem{layoutSection("server")}},
			{ID: "home-away", Label: "Home & away addresses", Items: []SettingsLayoutItem{layoutSection("network")}},
			{ID: "pins", Label: "Security", Description: "Profile PINs and the profile selector.", Items: []SettingsLayoutItem{
				layoutSection("security"), layoutGroup("", "display.alwaysShowProfileSelector"),
			}},
			{ID: "sharing", Label: "Sharing & privacy", Items: []SettingsLayoutItem{layoutSection("personSharing")}},
			{ID: "web-player", Label: "Web player video", Items: []SettingsLayoutItem{layoutSection("transmux")}},
			{ID: "media-tools", Label: "Media tools", Description: "Seek thumbnails and YouTube extraction.", Items: []SettingsLayoutItem{
				layoutGroup("Seek preview thumbnails",
					"playback.thumbnails.enabled", "playback.thumbnails.workers",
					"playback.thumbnails.seekrEnabled", "playback.thumbnails.seekrApiKey"),
				describedGroup("YouTube / yt-dlp", "Used to play trailers.", "playback.youtubeProxyUrl", "playback.ytdlpCookies"),
			}},
		},
	},
}
