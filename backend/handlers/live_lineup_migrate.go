package handlers

import (
	"context"
	"fmt"
	"log"
	"sort"

	"novastream/config"
	"novastream/models"
	"novastream/services/livelineup"
)

// lineupProfileSettings reads and writes the per-profile settings that could
// carry a category filter.
type lineupProfileSettings interface {
	Get(userID string) (*models.UserSettings, error)
	Update(userID string, settings models.UserSettings) error
}

// MigrateImportFilters moves the retired "Enabled Categories" filter of Live
// TV sources into lineups, where categories are managed now, and clears it
// from settings. What anyone can watch does not change:
//
//   - a filter in the server's settings becomes the server lineup blocking
//     every other category of that source (the filter never let a household
//     reach them either);
//   - a profile's own filter becomes that profile's lineup showing only those
//     categories. Where it named categories the server filter left out, its
//     household is allowed them, hidden for its other profiles.
//
// It runs at every start and does nothing once no filter is left. A filter
// that could not be moved stays in settings and keeps applying.
func (h *LiveLineupHandler) MigrateImportFilters(ctx context.Context, profileSettings lineupProfileSettings) error {
	settings, err := h.Config.Load()
	if err != nil {
		return fmt.Errorf("load settings: %w", err)
	}

	// The category list each server source lets through ("" entries: none).
	serverLists := make(map[string][]string)
	for id, list := range liveSourceCategoryFilters(globalResolvedLiveSource(settings)) {
		serverLists[id] = list
	}
	docs := make(map[livelineup.Scope]*livelineup.Document)
	doc := func(scope livelineup.Scope) (*livelineup.Document, error) {
		if existing := docs[scope]; existing != nil {
			return existing, nil
		}
		stored, err := h.Lineups.Get(ctx, scope)
		if err != nil {
			return nil, err
		}
		if stored == nil {
			stored = &livelineup.Document{}
		}
		docs[scope] = stored
		return stored, nil
	}
	if len(serverLists) > 0 {
		server, err := doc(livelineup.Scope{Type: livelineup.ScopeServer})
		if err != nil {
			return err
		}
		for id, list := range serverLists {
			server.AllowOnly(id, list)
		}
	}

	// Profiles with a filter of their own.
	var filtered []models.User
	if profileSettings != nil {
		for _, profile := range h.Users.List() {
			stored, err := profileSettings.Get(profile.ID)
			if err != nil || stored == nil || !liveTVSettingsHaveCategoryFilter(stored.LiveTV) {
				continue
			}
			filtered = append(filtered, profile)
			if profile.IsKidsProfile {
				continue // no Live TV: the filter is only cleared
			}
			own := liveSourceCategoryFilters(h.Live.resolveProfileLiveSourceForID(profile.ID, settings))
			for id, list := range own {
				if sameStrings(list, serverLists[id]) {
					continue
				}
				profileDoc, err := doc(livelineup.Scope{Type: livelineup.ScopeProfile, ID: profile.ID})
				if err != nil {
					return err
				}
				profileDoc.ShowOnly(id, list)
				if extras := stringsNotIn(list, serverLists[id]); len(serverLists[id]) > 0 && len(extras) > 0 && profile.AccountID != "" {
					account, err := doc(livelineup.Scope{Type: livelineup.ScopeAccount, ID: profile.AccountID})
					if err != nil {
						return err
					}
					account.AllowHidden(id, extras)
				}
			}
		}
	}
	if len(docs) == 0 && len(filtered) == 0 {
		return nil
	}

	// Lineups first: if anything fails the filters are still in settings.
	scopes := make([]livelineup.Scope, 0, len(docs))
	for scope := range docs {
		scopes = append(scopes, scope)
	}
	sort.Slice(scopes, func(a, b int) bool { return scopes[a].String() < scopes[b].String() })
	for _, scope := range scopes {
		if err := h.Lineups.Save(ctx, scope, docs[scope], "import-filter-migration"); err != nil {
			return fmt.Errorf("save %s lineup: %w", scope, err)
		}
	}
	if len(serverLists) > 0 {
		if err := h.Config.Update(func(current *config.Settings) error {
			clearConfigCategoryFilters(&current.Live)
			return nil
		}); err != nil {
			return fmt.Errorf("clear source category filters: %w", err)
		}
	}
	for _, profile := range filtered {
		stored, err := profileSettings.Get(profile.ID)
		if err != nil || stored == nil {
			continue
		}
		updated := *stored
		clearProfileCategoryFilters(&updated.LiveTV)
		if err := profileSettings.Update(profile.ID, updated); err != nil {
			return fmt.Errorf("clear category filter of profile %s: %w", profile.ID, err)
		}
	}
	log.Printf("[live-lineup] moved category filters into lineups: %d source(s), %d profile(s)", len(serverLists), len(filtered))
	return nil
}

// liveSourceCategoryFilters returns the category filter in force for each
// source of a resolved Live TV configuration (sources without one are left out).
func liveSourceCategoryFilters(resolved models.ResolvedLiveSource) map[string][]string {
	out := make(map[string][]string)
	for _, source := range resolvedLiveSources(resolved) {
		list := resolved.EnabledCategories
		if source.HasFilterOverride {
			list = source.Filter.EnabledCategories
		}
		if len(list) > 0 {
			out[source.ID] = list
		}
	}
	return out
}

func liveTVSettingsHaveCategoryFilter(live models.LiveTVSettings) bool {
	if live.Filtering != nil && len(live.Filtering.EnabledCategories) > 0 {
		return true
	}
	for _, source := range live.Sources {
		if len(source.EnabledCategories) > 0 || (source.Filtering != nil && len(source.Filtering.EnabledCategories) > 0) {
			return true
		}
	}
	return false
}

// clearConfigCategoryFilters removes the category lists that were moved into
// the server lineup: those of the sources in use. The channel limit each of
// them had stays exactly as it was, which is why a source keeps an empty list
// of its own (and takes over the shared limit it was following) instead of
// losing the list altogether. A source that is switched off was not moved and
// keeps its list, which applies again if it is switched back on, until the
// next start moves it.
func clearConfigCategoryFilters(live *config.LiveSettings) {
	candidates := live.Sources
	if len(candidates) == 0 {
		candidates = live.PlaylistSources
	}
	if len(candidates) == 0 {
		// One source configured the old way: the shared list is its list.
		live.Filtering.EnabledCategories = nil
		return
	}
	for _, source := range resolvedLiveSources(globalResolvedLiveSource(config.Settings{Live: *live})) {
		if source.ConfigIndex >= len(candidates) {
			continue
		}
		filtering := &candidates[source.ConfigIndex].Filtering
		if !source.HasFilterOverride && filtering.MaxChannels == 0 {
			filtering.MaxChannels = live.Filtering.MaxChannels
		}
		filtering.EnabledCategories = []string{}
	}
	for _, candidate := range candidates {
		if candidate.Filtering.EnabledCategories == nil && candidate.Filtering.MaxChannels == 0 {
			return // a source still follows the shared list
		}
	}
	live.Filtering.EnabledCategories = nil
}

// clearProfileCategoryFilters removes the category lists from a profile's
// Live TV settings. A source that only had a list gets an explicit "no
// channel limit", for the same reason as above.
func clearProfileCategoryFilters(live *models.LiveTVSettings) {
	if live.Filtering != nil {
		filtering := *live.Filtering
		filtering.EnabledCategories = nil
		live.Filtering = &filtering
		if filtering.MaxChannels == nil {
			live.Filtering = nil
		}
	}
	if len(live.Sources) == 0 {
		return
	}
	sources := make([]models.LivePlaylistSource, len(live.Sources))
	copy(sources, live.Sources)
	noLimit := 0
	for i := range sources {
		source := &sources[i]
		if source.Filtering != nil && source.Filtering.EnabledCategories != nil {
			filtering := *source.Filtering
			filtering.EnabledCategories = nil
			if filtering.MaxChannels == nil {
				filtering.MaxChannels = &noLimit
			}
			source.Filtering = &filtering
		}
		if source.EnabledCategories != nil {
			source.EnabledCategories = nil
			if source.MaxChannels == nil && source.Filtering == nil {
				source.MaxChannels = &noLimit
			}
		}
	}
	live.Sources = sources
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	return len(stringsNotIn(a, b)) == 0 && len(stringsNotIn(b, a)) == 0
}

// stringsNotIn returns the values of a that b does not contain.
func stringsNotIn(a, b []string) []string {
	have := make(map[string]bool, len(b))
	for _, value := range b {
		have[value] = true
	}
	var out []string
	for _, value := range a {
		if !have[value] {
			out = append(out, value)
		}
	}
	return out
}
