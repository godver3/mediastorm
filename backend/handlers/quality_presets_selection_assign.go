package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"novastream/config"
	"novastream/internal/arr"
	"novastream/models"
)

// Assign sets the preset for one profile (or device) and media type.
// Accounts may change their own profiles; the administrator any profile.
func (h *QualityPresetsHandler) Assign(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UserID       string  `json:"userId"`
		ClientID     string  `json:"clientId,omitempty"`
		MoviePreset  *string `json:"moviePreset"`
		SeriesPreset *string `json:"seriesPreset"`
		// Anime slots: nil keeps the current value, "inherit" clears it.
		AnimeMoviePreset  *string `json:"animeMoviePreset"`
		AnimeSeriesPreset *string `json:"animeSeriesPreset"`
		// PickerPresets (admin only): left out keeps the list, null offers
		// every preset the server offers, a list limits the profile to it.
		PickerPresets json.RawMessage `json:"pickerPresets"`
		// HiddenPresets (the profile itself or the admin): offered presets
		// the profile hides from its own pickers; left out keeps the list,
		// null or [] hides none.
		HiddenPresets json.RawMessage `json:"hiddenPresets"`
		// ShownPresets (the profile itself or the admin): presets the
		// administrator hides by default that the profile shows; left out
		// keeps the list, null or [] shows none of them.
		ShownPresets json.RawMessage `json:"shownPresets"`
	}
	if !decodeStrictPresetBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.UserID) == "" {
		writeJSONError(w, "userId is required", http.StatusBadRequest)
		return
	}
	master := isMasterRequest(r)
	if !h.canAccessProfile(r, in.UserID) {
		writeJSONError(w, "profile not found", http.StatusNotFound)
		return
	}
	if in.ClientID != "" && !h.deviceOfProfile(in.ClientID, in.UserID) {
		writeJSONError(w, fmt.Sprintf("device %q is not registered for this profile", in.ClientID), http.StatusNotFound)
		return
	}
	pickerGiven := len(in.PickerPresets) > 0
	var picker *[]string
	if pickerGiven {
		if !master {
			writeJSONError(w, "only the server administrator chooses which presets a profile is offered", http.StatusForbidden)
			return
		}
		var list []string
		if err := json.Unmarshal(in.PickerPresets, &list); err != nil {
			writeJSONError(w, "pickerPresets must be a list or null", http.StatusBadRequest)
			return
		}
		if string(in.PickerPresets) != "null" {
			clean := []string{}
			for _, id := range list {
				id = strings.TrimSpace(id)
				if strings.EqualFold(id, config.QualityPresetSimple) {
					id = config.QualityPresetSimple
				} else if _, err := h.Service.Get(r.Context(), id); err != nil {
					presetError(w, err)
					return
				}
				clean = append(clean, id)
			}
			picker = &clean
		}
	}
	// The profile's own overrides of what its pickers show: null or [] drops
	// them (the profile follows the administrator's defaults again).
	overrideList := func(raw json.RawMessage, field string) (*[]string, bool) {
		if in.ClientID != "" {
			writeJSONError(w, field+" belong to the profile, not to a device", http.StatusBadRequest)
			return nil, false
		}
		var list []string
		if err := json.Unmarshal(raw, &list); err != nil {
			writeJSONError(w, field+" must be a list or null", http.StatusBadRequest)
			return nil, false
		}
		seen := map[string]bool{}
		clean := []string{}
		for _, id := range list {
			id = strings.TrimSpace(id)
			if strings.EqualFold(id, config.QualityPresetSimple) {
				id = config.QualityPresetSimple
			} else if _, err := h.Service.Get(r.Context(), id); err != nil {
				presetError(w, err)
				return nil, false
			}
			if !seen[id] {
				seen[id] = true
				clean = append(clean, id)
			}
		}
		if len(clean) == 0 {
			return nil, true
		}
		return &clean, true
	}
	hiddenGiven, shownGiven := len(in.HiddenPresets) > 0, len(in.ShownPresets) > 0
	var hidden, shown *[]string
	if hiddenGiven {
		var ok bool
		if hidden, ok = overrideList(in.HiddenPresets, "hiddenPresets"); !ok {
			return
		}
	}
	if shownGiven {
		var ok bool
		if shown, ok = overrideList(in.ShownPresets, "shownPresets"); !ok {
			return
		}
	}
	// Profiles choose their own defaults only among the presets they are
	// offered; the administrator may assign any preset.
	allowed := func(id string) bool { return true }
	if !master {
		var settings config.Settings
		if h.Config != nil {
			settings, _ = h.Config.Load()
		}
		var profile *models.QualityPresetSelection
		if h.UserSettings != nil {
			if us, err := h.UserSettings.Get(in.UserID); err == nil && us != nil {
				profile = us.QualityPresets
			}
		}
		allowed = func(id string) bool {
			return settings.QualityPresets.OffersInPicker(id) && profile.AllowsPickerDefault(settings.QualityPresets.HiddenByDefault, id)
		}
	}
	// The stored choices: a slot sent back unchanged is kept even when it
	// is no longer offered (the administrator may have assigned it).
	var stored models.QualityPresetSelection
	if in.ClientID != "" {
		if h.ClientSettings != nil {
			if cs, err := h.ClientSettings.Get(in.ClientID, in.UserID); err == nil && cs != nil {
				stored = models.QualityPresetSelection{MoviePreset: cs.QualityPresetMovie, SeriesPreset: cs.QualityPresetSeries,
					AnimeMoviePreset: cs.QualityPresetAnimeMovie, AnimeSeriesPreset: cs.QualityPresetAnimeSeries}
			}
		}
	} else if h.UserSettings != nil {
		if us, err := h.UserSettings.Get(in.UserID); err == nil && us != nil && us.QualityPresets != nil {
			stored = *us.QualityPresets
		}
	}
	norm := func(v, current *string, app arr.App, anime bool) (*string, error) {
		if v == nil {
			return nil, nil
		}
		s := strings.TrimSpace(*v)
		if s == "" || s == "inherit" {
			return nil, nil
		}
		if current != nil && *current == s {
			return &s, nil
		}
		if !allowed(s) {
			return nil, errPresetNotOffered
		}
		if err := h.checkSlot(r.Context(), s, app, anime); err != nil {
			return nil, err
		}
		return &s, nil
	}
	movie, err := norm(in.MoviePreset, stored.MoviePreset, arr.AppRadarr, false)
	if err != nil {
		presetError(w, err)
		return
	}
	series, err := norm(in.SeriesPreset, stored.SeriesPreset, arr.AppSonarr, false)
	if err != nil {
		presetError(w, err)
		return
	}
	animeMovie, err := norm(in.AnimeMoviePreset, stored.AnimeMoviePreset, arr.AppRadarr, true)
	if err != nil {
		presetError(w, err)
		return
	}
	animeSeries, err := norm(in.AnimeSeriesPreset, stored.AnimeSeriesPreset, arr.AppSonarr, true)
	if err != nil {
		presetError(w, err)
		return
	}
	// keep returns the stored slot when the request left it out.
	keep := func(requested *string, chosen, stored *string) *string {
		if requested == nil {
			return stored
		}
		return chosen
	}
	if in.ClientID != "" {
		if h.ClientSettings == nil {
			writeJSONError(w, "device settings unavailable", http.StatusServiceUnavailable)
			return
		}
		cs, err := h.ClientSettings.Get(in.ClientID, in.UserID)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var next models.ClientFilterSettings
		if cs != nil {
			next = *cs
		}
		next.QualityPresetMovie = keep(in.MoviePreset, movie, next.QualityPresetMovie)
		next.QualityPresetSeries = keep(in.SeriesPreset, series, next.QualityPresetSeries)
		next.QualityPresetAnimeMovie = keep(in.AnimeMoviePreset, animeMovie, next.QualityPresetAnimeMovie)
		next.QualityPresetAnimeSeries = keep(in.AnimeSeriesPreset, animeSeries, next.QualityPresetAnimeSeries)
		movie, series = next.QualityPresetMovie, next.QualityPresetSeries
		animeMovie, animeSeries = next.QualityPresetAnimeMovie, next.QualityPresetAnimeSeries
		if err := h.ClientSettings.Update(in.ClientID, in.UserID, next); err != nil {
			writeJSONError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// Settings are only kept for registered devices and profiles; anything
		// else is dropped on save, which must not look like success.
		if movie != nil || series != nil || animeMovie != nil || animeSeries != nil {
			if saved, err := h.ClientSettings.Get(in.ClientID, in.UserID); err != nil || saved == nil || (saved.QualityPresetMovie == nil && saved.QualityPresetSeries == nil && saved.QualityPresetAnimeMovie == nil && saved.QualityPresetAnimeSeries == nil) {
				writeJSONError(w, fmt.Sprintf("device %q is not registered for this profile", in.ClientID), http.StatusNotFound)
				return
			}
		}
	} else {
		if h.UserSettings == nil {
			writeJSONError(w, "profile settings unavailable", http.StatusServiceUnavailable)
			return
		}
		us, err := h.UserSettings.Get(in.UserID)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var next models.UserSettings
		if us != nil {
			next = *us
		}
		if !pickerGiven {
			picker = stored.PickerPresets
		}
		if !hiddenGiven {
			hidden = stored.HiddenPresets
		}
		if !shownGiven {
			shown = stored.ShownPresets
		}
		sel := &models.QualityPresetSelection{PickerPresets: picker, HiddenPresets: hidden, ShownPresets: shown,
			MoviePreset: keep(in.MoviePreset, movie, stored.MoviePreset), SeriesPreset: keep(in.SeriesPreset, series, stored.SeriesPreset),
			AnimeMoviePreset: keep(in.AnimeMoviePreset, animeMovie, stored.AnimeMoviePreset), AnimeSeriesPreset: keep(in.AnimeSeriesPreset, animeSeries, stored.AnimeSeriesPreset)}
		movie, series = sel.MoviePreset, sel.SeriesPreset
		animeMovie, animeSeries = sel.AnimeMoviePreset, sel.AnimeSeriesPreset
		if sel.IsEmpty() {
			sel = nil
		}
		next.QualityPresets = sel
		if err := h.UserSettings.Update(in.UserID, next); err != nil {
			writeJSONError(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	h.clearCaches()
	presetJSON(w, http.StatusOK, presetAssign{MoviePreset: movie, SeriesPreset: series, AnimeMoviePreset: animeMovie, AnimeSeriesPreset: animeSeries, PickerPresets: picker, HiddenPresets: hidden, ShownPresets: shown})
}

// canAccessProfile: the administrator may read and change every profile,
// an account only its own.
func (h *QualityPresetsHandler) canAccessProfile(r *http.Request, profileID string) bool {
	if isMasterRequest(r) {
		return true
	}
	account := requestAccountID(r)
	return account != "" && h.ProfileOwner != nil && h.ProfileOwner(profileID) == account
}

// deviceOfProfile reports whether a registered device has been used by the
// profile; device choices are only read and written for such pairs.
func (h *QualityPresetsHandler) deviceOfProfile(clientID, profileID string) bool {
	if h.Devices == nil {
		return false
	}
	c, err := h.Devices.Get(clientID)
	if err != nil || c == nil {
		return false
	}
	return c.UserID == profileID || h.Devices.HasProfile(clientID, profileID)
}

// deviceOfOtherProfile reports a registered device the profile has never
// used. An unknown device is nobody else's; a lookup error counts as
// someone else's, so nothing is revealed.
func (h *QualityPresetsHandler) deviceOfOtherProfile(clientID, profileID string) bool {
	if h.Devices == nil {
		return false
	}
	c, err := h.Devices.Get(clientID)
	if err != nil {
		return true
	}
	if c == nil {
		return false
	}
	return c.UserID != profileID && !h.Devices.HasProfile(clientID, profileID)
}

// keepUserQualityPresets keeps a profile's stored preset choices when its
// settings are replaced as a whole document. They change only through
// /quality-presets/assign, which checks what the caller may choose; clients
// that send back settings without them must not clear them either.
func keepUserQualityPresets(settings *models.UserSettings, previous *models.UserSettings) {
	settings.QualityPresets = nil
	if previous != nil && previous.QualityPresets != nil {
		kept := *previous.QualityPresets
		settings.QualityPresets = &kept
	}
}

// keepClientQualityPresets is keepUserQualityPresets for a device's settings.
func keepClientQualityPresets(settings *models.ClientFilterSettings, previous *models.ClientFilterSettings) {
	settings.QualityPresetMovie, settings.QualityPresetSeries = nil, nil
	settings.QualityPresetAnimeMovie, settings.QualityPresetAnimeSeries = nil, nil
	if previous != nil {
		settings.QualityPresetMovie, settings.QualityPresetSeries = previous.QualityPresetMovie, previous.QualityPresetSeries
		settings.QualityPresetAnimeMovie, settings.QualityPresetAnimeSeries = previous.QualityPresetAnimeMovie, previous.QualityPresetAnimeSeries
	}
}

// libraryCopyName names the "Library copy" choice (config.QualityPresetLocal).
const libraryCopyName = "Library copy"
