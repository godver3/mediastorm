package handlers

import "strings"

// basicSettingPaths lists the settings shown at the Basic level of the admin
// settings page: the ones nearly every user wants to see or must fill in to get
// working (credentials, a source's address, core quality and language choices).
// Every other field is Advanced. A newly added setting therefore starts out
// Advanced; promote it here only when most users will want it.
//
// Paths are the schema path: section, then field keys, joined with dots. Array
// sections use their item field keys ("indexers.url"), and nested arrays include
// the array key ("live.sources.playlistUrl").
var basicSettingPaths = []string{
	// Sources: what's needed to add and enable each provider.
	"usenet.enabled", "usenet.name", "usenet.host", "usenet.port", "usenet.ssl",
	"usenet.username", "usenet.password", "usenet.connections",
	"indexers.enabled", "indexers.name", "indexers.type", "indexers.url", "indexers.apiKey",
	"debridProviders.enabled", "debridProviders.name", "debridProviders.provider", "debridProviders.apiKey",
	"torrentScrapers.enabled", "torrentScrapers.name", "torrentScrapers.type", "torrentScrapers.url", "torrentScrapers.apiKey",
	"usenetEngines.enabled", "usenetEngines.name", "usenetEngines.type", "usenetEngines.baseUrl",
	"usenetEngines.apiKey", "usenetEngines.username", "usenetEngines.password",
	"usenetEngines.webdavBaseUrl", "usenetEngines.webdavUsername", "usenetEngines.webdavPassword",

	// Live TV sources: the connection details for each source type.
	"live.sources.enabled", "live.sources.name", "live.sources.mode", "live.sources.playlistUrl",
	"live.sources.xtreamHost", "live.sources.xtreamUsername", "live.sources.xtreamPassword",
	"live.sources.stalkerPortalUrl", "live.sources.stalkerMac", "live.sources.hdhomerunHost",
	"live.sources.manifestUrl", "live.sources.epg.enabled", "live.sources.epg.xmltvUrl",
	"liveTV.sources.enabled", "liveTV.sources.name", "liveTV.sources.mode", "liveTV.sources.playlistUrl",
	"liveTV.sources.xtreamHost", "liveTV.sources.xtreamUsername", "liveTV.sources.xtreamPassword",
	"liveTV.sources.stalkerPortalUrl", "liveTV.sources.stalkerMac", "liveTV.sources.hdhomerunHost",
	"liveTV.sources.manifestUrl", "liveTV.sources.epg.enabled", "liveTV.sources.epg.xmltvUrl",

	// Metadata, ratings and subtitles accounts.
	"metadata.tmdbApiKey", "metadata.tvdbApiKey", "metadata.primaryLanguage",
	"mdblist.enabled", "mdblist.apiKey",
	"subtitles.openSubtitlesUsername", "subtitles.openSubtitlesPassword",
	"subtitles.subdlApiKey", "subtitles.subsourceApiKey",

	// Search and result quality.
	"streaming.serviceMode",
	"filtering.maxResolution", "filtering.maxSizeMovieGb", "filtering.maxSizeEpisodeGb",
	"filtering.hdrDvPolicy", "filtering.filterOutTerms", "filtering.preferredTerms",

	// Playback.
	"playback.preferredPlayer", "playback.preferredAudioLanguage",
	"playback.preferredSubtitleLanguage", "playback.preferredSubtitleMode", "playback.subtitleSize",
	"playback.matchFrameRate", "playback.creditsDetectionEnabled", "playback.creditsAutoSkip",
	"playback.autoPlayTrailersTV",

	// Apps and home screen.
	"display.appLanguage", "display.appearance.accentColor", "display.hideWatched",
	"display.navigationTabVisibility", "display.simpleMode", "clientUI.showClock",
	"homeShelves.shelves",

	// Access and connectivity.
	"security.enforceProfilePins",
	"network.homeBackendUrl", "network.remoteBackendUrl", "network.homeWifiSSID",
	"server.externalBackendUrl",
}

func init() { markAdvancedSettings(SettingsSchema, basicSettingPaths) }

// markAdvancedSettings sets "advanced": true on every schema field that is not
// Basic, and on every section with no Basic field left. A listed path also keeps
// everything beneath it Basic (e.g. each field of a home shelf).
func markAdvancedSettings(schema map[string]interface{}, basicPaths []string) {
	basic := make(map[string]bool, len(basicPaths))
	for _, path := range basicPaths {
		basic[path] = true
	}
	for sectionKey, raw := range schema {
		section, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		fields, _ := section["fields"].(map[string]interface{})
		if !markAdvancedFields(sectionKey, fields, basic, basic[sectionKey]) {
			section["advanced"] = true
		}
	}
	// A parent section stays Basic when one of its child sections ("homeShelves.shelves",
	// "live.sources") is Basic; otherwise hiding the parent would hide the child too.
	for sectionKey, raw := range schema {
		section, ok := raw.(map[string]interface{})
		if !ok || section["advanced"] == true {
			continue
		}
		if parent, _, found := strings.Cut(sectionKey, "."); found {
			if def, ok := schema[parent].(map[string]interface{}); ok {
				delete(def, "advanced")
			}
		}
	}
}

// markAdvancedFields marks the fields under prefix and reports whether any is Basic.
func markAdvancedFields(prefix string, fields map[string]interface{}, basic map[string]bool, inheritedBasic bool) bool {
	anyBasic := false
	for key, raw := range fields {
		def, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		path := prefix + "." + key
		isBasic := inheritedBasic || basic[path]
		if children, ok := def["fields"].(map[string]interface{}); ok {
			if markAdvancedFields(path, children, basic, isBasic) {
				isBasic = true
			}
		}
		if isBasic {
			anyBasic = true
		} else {
			def["advanced"] = true
		}
	}
	return anyBasic
}

// isBasicSettingPath reports whether path is listed, for tests.
func isBasicSettingPath(path string) bool {
	for _, candidate := range basicSettingPaths {
		if candidate == path || strings.HasPrefix(path, candidate+".") {
			return true
		}
	}
	return false
}
