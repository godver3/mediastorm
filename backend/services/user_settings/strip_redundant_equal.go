package user_settings

import (
	"reflect"
	"slices"
	"sort"

	"novastream/config"
	"novastream/models"
)

// stringSliceEqualUnordered compares two slices ignoring order.
func stringSliceEqualUnordered(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	aCopy := make([]string, len(a))
	copy(aCopy, a)
	bCopy := make([]string, len(b))
	copy(bCopy, b)
	sort.Strings(aCopy)
	sort.Strings(bCopy)
	for i := range aCopy {
		if aCopy[i] != bCopy[i] {
			return false
		}
	}
	return true
}

// stringSliceEqualOrdered compares two slices in order.
func stringSliceEqualOrdered(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func appearanceEqual(a, b models.AppearanceSettings) bool {
	if (a.FontScale == nil) != (b.FontScale == nil) {
		return false
	}
	if a.FontScale != nil && b.FontScale != nil && *a.FontScale != *b.FontScale {
		return false
	}
	if a.AccentColor != b.AccentColor ||
		a.TextColor != b.TextColor ||
		a.SecondaryTextColor != b.SecondaryTextColor ||
		a.BackgroundColor != b.BackgroundColor ||
		a.ModalBackgroundColor != b.ModalBackgroundColor ||
		a.ButtonStyle != b.ButtonStyle ||
		a.ButtonRadius != b.ButtonRadius {
		return false
	}
	if (a.HighContrast == nil) != (b.HighContrast == nil) {
		return false
	}
	if a.HighContrast != nil && b.HighContrast != nil && *a.HighContrast != *b.HighContrast {
		return false
	}
	if (a.ReduceOverlays == nil) != (b.ReduceOverlays == nil) {
		return false
	}
	if a.ReduceOverlays != nil && b.ReduceOverlays != nil && *a.ReduceOverlays != *b.ReduceOverlays {
		return false
	}
	return true
}

// shelfConfigsEqual compares explicit user shelf values against global shelves.
// A global shelf missing from the user list is inherited, not an override.
func shelfConfigsEqual(user []models.ShelfConfig, global []config.ShelfConfig) bool {
	globalByID := make(map[string]config.ShelfConfig)
	for _, gs := range global {
		globalByID[gs.ID] = gs
	}
	for _, us := range user {
		gs, ok := globalByID[us.ID]
		if !ok {
			return false
		}
		if us.Name != gs.Name || us.Enabled != gs.Enabled || us.Order != gs.Order ||
			(us.Type != "" && us.Type != gs.Type) ||
			(us.LibraryID != "" && us.LibraryID != gs.LibraryID) ||
			(us.ListURL != "" && us.ListURL != gs.ListURL) ||
			(us.AddonManifestURL != "" && us.AddonManifestURL != gs.AddonManifestURL) ||
			(us.AddonCatalogType != "" && us.AddonCatalogType != gs.AddonCatalogType) ||
			(us.AddonCatalogID != "" && us.AddonCatalogID != gs.AddonCatalogID) ||
			(us.AddonName != "" && us.AddonName != gs.AddonName) ||
			(us.TMDBSourceType != "" && us.TMDBSourceType != gs.TMDBSourceType) ||
			(us.TMDBSourceID != "" && us.TMDBSourceID != gs.TMDBSourceID) ||
			(us.TMDBSourceName != "" && us.TMDBSourceName != gs.TMDBSourceName) ||
			(us.TMDBMediaType != "" && us.TMDBMediaType != gs.TMDBMediaType) ||
			(us.TMDBDiscoverQuery != "" && us.TMDBDiscoverQuery != gs.TMDBDiscoverQuery) ||
			us.Limit != gs.Limit ||
			us.HideUnreleased != gs.HideUnreleased ||
			(us.Sort != "" && us.Sort != gs.Sort) ||
			(us.TraktAccountID != "" && us.TraktAccountID != gs.TraktAccountID) ||
			(us.TraktListType != "" && us.TraktListType != gs.TraktListType) ||
			(us.TraktListID != "" && us.TraktListID != gs.TraktListID) ||
			(us.SimklAccountID != "" && us.SimklAccountID != gs.SimklAccountID) ||
			(us.SimklListType != "" && us.SimklListType != gs.SimklListType) ||
			(us.SimklMediaType != "" && us.SimklMediaType != gs.SimklMediaType) ||
			(us.LetterboxdListID != "" && us.LetterboxdListID != gs.LetterboxdListID) ||
			(us.LetterboxdListURL != "" && us.LetterboxdListURL != gs.LetterboxdListURL) ||
			(us.AnimateLogoOnlyOnFocus != gs.AnimateLogoOnlyOnFocus) ||
			(us.ShowCollectionTitles != gs.ShowCollectionTitles) ||
			(us.ShowCollectionCounts != gs.ShowCollectionCounts) ||
			!topTenFiltersEqual(us, gs) ||
			(len(us.StreamingServices) > 0 && !reflect.DeepEqual(us.StreamingServices, config.CloneStreamingServices(gs.StreamingServices))) ||
			(len(us.CollectionItems) > 0 && !reflect.DeepEqual(us.CollectionItems, config.CloneCollectionHubItems(gs.CollectionItems))) ||
			!calendarSettingsEqual(us.CalendarSources, gs.CalendarSources) {
			return false
		}
	}
	return true
}

func mergeShelvesWithGlobal(user []models.ShelfConfig, global []config.ShelfConfig) []models.ShelfConfig {
	if len(global) == 0 {
		return user
	}
	merged := append([]models.ShelfConfig(nil), user...)
	existing := make(map[string]bool, len(merged))
	for _, shelf := range merged {
		existing[shelf.ID] = true
	}
	for _, shelf := range config.CloneShelfConfigs(global) {
		if !existing[shelf.ID] {
			merged = append(merged, shelf)
			existing[shelf.ID] = true
		}
	}
	return merged
}

func calendarSettingsEqual(user models.CalendarSettings, global config.CalendarSourceSettings) bool {
	if !explicitBoolPtrEqual(user.Watchlist, global.Watchlist) ||
		!explicitBoolPtrEqual(user.History, global.History) ||
		!explicitBoolPtrEqual(user.Trending, global.Trending) ||
		!explicitBoolPtrEqual(user.TopTrending, global.TopTrending) ||
		!explicitBoolPtrEqual(user.MDBLists, global.MDBLists) {
		return false
	}
	if user.MDBListShelves == nil {
		return true
	}
	if len(user.MDBListShelves) != len(global.MDBListShelves) {
		return false
	}
	for k, v := range user.MDBListShelves {
		if global.MDBListShelves[k] != v {
			return false
		}
	}
	return true
}

func explicitBoolPtrEqual(user, global *bool) bool {
	if user == nil {
		return true
	}
	if global == nil {
		return !*user
	}
	return *user == *global
}

// topTenFiltersEqual compares the Top 10 content controls the profile sets;
// unset profile fields inherit the global value (handlers.topTenShelfConfig).
func topTenFiltersEqual(us models.ShelfConfig, gs config.ShelfConfig) bool {
	return (len(us.OriginCountries) == 0 || (slices.Equal(us.OriginCountries, gs.OriginCountries) && us.OriginCountryMode == gs.OriginCountryMode)) &&
		(len(us.OriginalLanguages) == 0 || (slices.Equal(us.OriginalLanguages, gs.OriginalLanguages) && us.OriginalLanguageMode == gs.OriginalLanguageMode)) &&
		(us.MovieReleaseFilter == "" || us.MovieReleaseFilter == gs.MovieReleaseFilter)
}
