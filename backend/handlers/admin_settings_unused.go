package handlers

import "strings"

// nativeUnusedSettings are client settings no current client reads: neither native app
// (tvOS/iOS, Android TV/mobile) nor the /watch web client; only the retired Expo app did.
// The admin page hides them. Stored values and the settings API are unchanged, so removing a
// path here brings its row back (re-add it to SettingsLayout too). Audited 2026-12-04.
var nativeUnusedSettings = []string{
	// Theme: of display.appearance only backgroundColor (Android) and accentColor (all apps) are read.
	"display.appearance.fontScale",
	"display.appearance.textColor",
	"display.appearance.secondaryTextColor",
	"display.appearance.modalBackgroundColor",
	"display.appearance.buttonStyle",
	"display.appearance.buttonRadius",
	"display.appearance.highContrast",
	"display.appearance.reduceOverlays",
	// Home and details.
	"display.simpleMode",
	"display.simpleModeHomeShelves",
	"display.enableHeroArtPanning",
	"display.enableHeroArtRotation",
	"display.enableAnimations",
	"display.hideContinueWatchingHeroMetadata",
	"display.hideDetailsPoster",
	"display.moveDetailsRatingsToMetadata",
	"display.showSeriesBackdropForMissingEpisodeArt",
	"display.showStreamSourceInfo",
	"display.watchStateIconStyle",
	"display.disableTvHomeCardDimming",
	"display.appLanguage",
	// Branding.
	"display.branding.settingsTvImageUrl",
	"display.branding.settingsTvImageUpload",
	// Playback.
	"playback.preferredPlayer",
	"playback.pauseWhenAppInactive",
	"playback.prerollMode",
	"playback.prerollAssetId",
	"playback.prerollMediaScope",
	"playback.prerollSkipIfPrequeueReady",
	"playback.rewindOnPlaybackStart",
	"playback.rewindOnResumeFromPause",
	"playback.seekForwardSeconds",
	"playback.seekBackwardSeconds",
	"playback.subtitleFont",
	"playback.subtitleUseCropDetectPosition",
}

func init() { hideNativeUnusedSettings(SettingsSchema, SettingsLayout) }

// hideNativeUnusedSettings flags each nativeUnusedSettings field "unused" in the schema, which
// the page skips (not "hidden": the settings API drops hidden fields, and clients still get
// these), and drops it from the layout along with any group or panel left empty.
func hideNativeUnusedSettings(schema map[string]interface{}, layout []SettingsLayoutCategory) {
	for _, path := range nativeUnusedSettings {
		section, field, _ := strings.Cut(path, ".")
		sectionDef, _ := schema[section].(map[string]interface{})
		fields, _ := sectionDef["fields"].(map[string]interface{})
		if def, ok := fields[field].(map[string]interface{}); ok {
			def["unused"] = true
		}
	}
	removeLayoutFields(layout, nativeUnusedSettings)
}

// removeLayoutFields drops the given field paths from the layout, along with any group or panel
// left empty.
func removeLayoutFields(layout []SettingsLayoutCategory, paths []string) {
	unused := make(map[string]bool, len(paths))
	for _, path := range paths {
		unused[path] = true
	}
	for c := range layout {
		panels := layout[c].Panels[:0]
		for _, panel := range layout[c].Panels {
			items := panel.Items[:0]
			for _, item := range panel.Items {
				if item.Section == "" && item.Children == "" {
					kept := item.Fields[:0]
					for _, path := range item.Fields {
						if !unused[path] {
							kept = append(kept, path)
						}
					}
					item.Fields = kept
					if len(kept) == 0 {
						continue
					}
				}
				items = append(items, item)
			}
			panel.Items = items
			if len(items) > 0 {
				panels = append(panels, panel)
			}
		}
		layout[c].Panels = panels
	}
}
