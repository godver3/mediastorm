package handlers

// pageHiddenSettings are settings whose defaults are right for everyone: internal tuning,
// paths the Docker image provides, and switches whose "off" only breaks something. The admin
// page doesn't show them, but they stay in the schema, the settings API and settings.json, so
// a value edited there by hand still applies. Each entry is {schema section, field key}; the
// section may be an array section such as "live.sources".
var pageHiddenSettings = [][2]string{
	// Stream resolution race tuning. The race itself (resolveFirstReadySource) stays visible
	// under Advanced: it trades strict ranking for speed, and installs from when it defaulted
	// to off still have that saved.
	{"streaming", "resolutionEndRaceEarly"},
	{"streaming", "resolutionSettleWindowMs"},
	{"streaming", "usenetResolutionTimeoutSec"},
	{"streaming", "maxAlternateTitleSearches"},
	{"streaming", "maxDailyUsenetQueries"},

	// Usenet engine internals.
	{"usenetEngines", "apiPath"},
	{"usenetEngines", "pollIntervalSeconds"},
	{"usenetEngines", "timeoutSeconds"},

	// Switches whose off position only breaks something.
	{"filtering", "realDebridRestrictedTermsFilterEnabled"},
	{"playback", "streamMigrationEnabled"},
	{"playback", "liveClosedCaptionExtraction"},

	// Buffer, worker and ffmpeg tuning.
	{"filtering", "adaptiveTargetBufferFactor"},
	{"playback", "thumbnails.workers"},
	{"transmux", "ffmpegPath"},
	{"transmux", "ffprobePath"},
	{"live.sources", "playlistCacheTtlHours"},
	{"live.sources", "probeSizeMb"},
	{"live.sources", "analyzeDurationSec"},
	{"liveTV", "playlistCacheTtlHours"},
	{"liveTV", "probeSizeMb"},
	{"liveTV", "analyzeDurationSec"},
	{"liveTV.sources", "playlistCacheTtlHours"},
	{"liveTV.sources", "probeSizeMb"},
	{"liveTV.sources", "analyzeDurationSec"},
}

func init() { hidePageHiddenSettings(SettingsSchema, SettingsLayout) }

// hidePageHiddenSettings marks each pageHiddenSettings field "unused", which the page skips
// (single fields and array-item editors alike) without dropping it from the settings API, and
// drops it from the layout.
func hidePageHiddenSettings(schema map[string]interface{}, layout []SettingsLayoutCategory) {
	paths := make([]string, 0, len(pageHiddenSettings))
	for _, entry := range pageHiddenSettings {
		sectionDef, _ := schema[entry[0]].(map[string]interface{})
		fields, _ := sectionDef["fields"].(map[string]interface{})
		if def, ok := fields[entry[1]].(map[string]interface{}); ok {
			def["unused"] = true
		}
		paths = append(paths, entry[0]+"."+entry[1])
	}
	removeLayoutFields(layout, paths)
}
