package handlers

import (
	"fmt"
	"strings"

	"novastream/config"
	"novastream/models"
)

// settingsSections is the set of settings sections to copy between people.
type settingsSections map[string]bool

const (
	settingsSectionPlayback = "playback" // playback, audio and subtitles
	settingsSectionQuality  = "quality"  // filtering, ranking and quality presets
	settingsSectionHome     = "home"     // home shelves
	settingsSectionDisplay  = "display"  // display and app preferences
	settingsSectionLive     = "live"     // Live TV, sports, calendar, recordings
)

func allSettingsSections() settingsSections {
	return settingsSections{
		settingsSectionPlayback: true, settingsSectionQuality: true, settingsSectionHome: true,
		settingsSectionDisplay: true, settingsSectionLive: true,
	}
}

func parseSettingsSections(names []string) (settingsSections, error) {
	known, sections := allSettingsSections(), settingsSections{}
	for _, name := range names {
		if !known[name] {
			return nil, fmt.Errorf("unknown settings section %q", name)
		}
		sections[name] = true
	}
	if len(sections) == 0 {
		return nil, fmt.Errorf("choose at least one section to copy")
	}
	return sections, nil
}

type settingsCopyRules struct {
	Sections      settingsSections
	NewProfile    bool // the target was just created from the source
	SameHousehold bool
	SameKidsState bool              // both or neither are kids profiles
	ListIDs       map[string]string // source custom list ID -> the target's copy
	ServerShelves map[string]bool   // shelf IDs the server offers everyone
}

// mergeCopiedSettings returns to with the chosen sections taken from from.
//
// Limits and access stay with the target: stream limits, the administrator's
// preset list, and the Live TV provider connection with its credentials.
func mergeCopiedSettings(from, to models.UserSettings, rules settingsCopyRules) models.UserSettings {
	if rules.Sections[settingsSectionPlayback] {
		limit := to.Playback.MaxConcurrentStreams
		to.Playback = from.Playback
		to.Playback.MaxConcurrentStreams = limit
		to.Metadata = from.Metadata
	}
	if rules.Sections[settingsSectionQuality] {
		to.Filtering, to.AnimeFiltering, to.Ranking = from.Filtering, from.AnimeFiltering, from.Ranking
		if rules.NewProfile {
			to.QualityPresets = from.QualityPresets
		} else {
			to.QualityPresets = copiedQualityPresets(from.QualityPresets, to.QualityPresets)
		}
	}
	if rules.Sections[settingsSectionDisplay] {
		simpleMode, simpleShelves := to.Display.SimpleMode, to.Display.SimpleModeHomeShelves
		to.Display, to.ClientUI = from.Display, from.ClientUI
		to.Display.SimpleModeHomeShelves = simpleShelves // goes with the home shelves
		if !rules.SameKidsState {
			to.Display.SimpleMode = simpleMode
		}
		if rules.SameHousehold {
			to.Network = from.Network // the household's Wi-Fi name and server addresses
		}
	}
	if rules.Sections[settingsSectionHome] {
		to.HomeShelves = from.HomeShelves
		to.Display.SimpleModeHomeShelves = from.Display.SimpleModeHomeShelves
		portShelves(&to, rules)
	}
	if rules.Sections[settingsSectionLive] {
		previous := to.LiveTV
		to.LiveTV = from.LiveTV
		keepLiveProviderConnection(&to.LiveTV, previous)
		to.LiveTV.MaxStreams = previous.MaxStreams
		to.SportsPreferences, to.Calendar, to.Recordings = from.SportsPreferences, from.Calendar, from.Recordings
	}
	return to
}

// copiedQualityPresets takes from's choices but keeps the administrator's
// preset list for the target, dropping default presets that list doesn't allow.
func copiedQualityPresets(from, to *models.QualityPresetSelection) *models.QualityPresetSelection {
	var next models.QualityPresetSelection
	if from != nil {
		next = *from
	}
	next.PickerPresets = nil
	if to != nil {
		next.PickerPresets = to.PickerPresets
	}
	allowed := models.QualityPresetSelection{PickerPresets: next.PickerPresets}
	for _, preset := range []**string{&next.MoviePreset, &next.SeriesPreset, &next.AnimeMoviePreset, &next.AnimeSeriesPreset} {
		if *preset != nil && !allowed.AllowsPicker(**preset) {
			*preset = nil
		}
	}
	if next.IsEmpty() {
		return nil
	}
	return &next
}

// serverShelfIDs lists the shelves configured for the whole server.
func serverShelfIDs(home config.HomeShelvesSettings) map[string]bool {
	ids := make(map[string]bool)
	for _, shelf := range home.Shelves {
		ids[shelf.ID] = true
	}
	for _, view := range home.Views {
		if view.Shelves != nil {
			for _, shelf := range *view.Shelves {
				ids[shelf.ID] = true
			}
		}
	}
	return ids
}

// portShelves drops the copied shelves that can't work for the target and
// every reference to them: custom lists the target has no copy of, and, across
// households, lists of the other household's linked accounts.
func portShelves(settings *models.UserSettings, rules settingsCopyRules) {
	dropped := make(map[string]bool)
	port := func(shelves []models.ShelfConfig) []models.ShelfConfig {
		if shelves == nil {
			return nil
		}
		kept := make([]models.ShelfConfig, 0, len(shelves))
		for _, shelf := range shelves {
			if portShelf(&shelf, rules) {
				kept = append(kept, shelf)
			} else {
				dropped[shelf.ID] = true
			}
		}
		return kept
	}

	home := &settings.HomeShelves
	home.Shelves = port(home.Shelves)
	for name, view := range home.Views {
		if view.Shelves != nil {
			shelves := port(*view.Shelves)
			view.Shelves = &shelves
			home.Views[name] = view
		}
	}
	if len(dropped) == 0 {
		return
	}

	dropReferences := func(shelves []models.ShelfConfig) {
		for i := range shelves {
			var links []models.CollectionHubLink
			for _, link := range shelves[i].CollectionItems {
				if !dropped[link.SourceShelfID] {
					links = append(links, link)
				}
			}
			shelves[i].CollectionItems = links
		}
	}
	dropReferences(home.Shelves)
	if dropped[home.MobileTopShelfSourceID] {
		home.MobileTopShelfMode, home.MobileTopShelfSourceID = "", ""
	}
	if dropped[home.TVTopShelfSourceID] {
		home.TVTopShelfMode, home.TVTopShelfSourceID = "", ""
	}
	for name, view := range home.Views {
		if view.Shelves != nil {
			dropReferences(*view.Shelves)
		}
		if view.MobileTopShelfSourceID != nil && dropped[*view.MobileTopShelfSourceID] {
			view.MobileTopShelfMode, view.MobileTopShelfSourceID = nil, nil
		}
		if view.TVTopShelfSourceID != nil && dropped[*view.TVTopShelfSourceID] {
			view.TVTopShelfMode, view.TVTopShelfSourceID = nil, nil
		}
		home.Views[name] = view
	}
	if ids := settings.Display.SimpleModeHomeShelves; ids != nil {
		kept := make([]string, 0, len(*ids))
		for _, id := range *ids {
			if !dropped[id] {
				kept = append(kept, id)
			}
		}
		settings.Display.SimpleModeHomeShelves = &kept
	}
}

// portShelf points a custom list shelf at the target's copy of the list and
// reports whether the shelf can be used by the target.
func portShelf(shelf *models.ShelfConfig, rules settingsCopyRules) bool {
	if listID, ok := strings.CutPrefix(shelf.ListURL, customListShelfURLPrefix); ok {
		newID := rules.ListIDs[listID]
		shelf.ListURL = customListShelfURLPrefix + newID
		return newID != ""
	}
	if rules.SameHousehold || rules.ServerShelves[shelf.ID] {
		return true
	}
	return shelf.TraktAccountID == "" && shelf.SimklAccountID == "" && shelf.PublicMetaDBAccountID == ""
}
