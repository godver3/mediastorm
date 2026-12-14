package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/internal/arr"
	"novastream/models"
	"novastream/services/qualityprofiles"
)

type presetListResponse struct {
	Disabled             bool                      `json:"disabled"`
	Presets              []qualityprofiles.Summary `json:"presets"`
	MoviePreset          string                    `json:"moviePreset"`
	SeriesPreset         string                    `json:"seriesPreset"`
	AllowRequestOverride bool                      `json:"allowRequestOverride"`
	PickerPresets        []string                  `json:"pickerPresets"`
	HiddenByDefault      []string                  `json:"hiddenByDefault"`
	AnimeMoviePreset     string                    `json:"animeMoviePreset"`
	AnimeSeriesPreset    string                    `json:"animeSeriesPreset"`
	AnimeOnlyInPickers   bool                      `json:"animeOnlyInPickers"`
	IgnoreLibraryCopies  bool                      `json:"ignoreLibraryCopies"`
	Sources              []qualityprofiles.Source  `json:"sources"`
	Assignments          map[string]presetAssign   `json:"assignments,omitempty"`
}

type presetAssign struct {
	MoviePreset       *string `json:"moviePreset"`
	SeriesPreset      *string `json:"seriesPreset"`
	AnimeMoviePreset  *string `json:"animeMoviePreset"`
	AnimeSeriesPreset *string `json:"animeSeriesPreset"`
	// PickerPresets is the profile's own list of picker presets (nil: all
	// the server offers).
	PickerPresets *[]string `json:"pickerPresets"`
	// HiddenPresets are offered presets the profile hides from its own
	// pickers (nil: none).
	HiddenPresets *[]string `json:"hiddenPresets"`
	// ShownPresets are presets hidden by default that the profile shows
	// (nil: none).
	ShownPresets *[]string `json:"shownPresets"`
}

// List returns every preset and the current selection.
func (h *QualityPresetsHandler) List(w http.ResponseWriter, r *http.Request) {
	presets, err := h.Service.List(r.Context())
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	master := isMasterRequest(r)
	resp := presetListResponse{Presets: []qualityprofiles.Summary{}, Sources: []qualityprofiles.Source{}}
	if master {
		resp.Sources = h.Service.Sources()
	}
	for _, p := range presets {
		sum := p.Summary()
		if !master && sum.LastError != "" {
			sum.LastError = "the last update check failed"
		}
		if a, err := h.Service.Active(r.Context(), p.ID); err != nil {
			sum.FormatErrors = 1
		} else {
			sum.FormatErrors = len(a.Errors)
		}
		resp.Presets = append(resp.Presets, sum)
	}
	if h.Config != nil {
		if s, err := h.Config.Load(); err == nil {
			resp.Disabled = s.QualityPresets.Disabled
			resp.MoviePreset = s.QualityPresets.MoviePreset
			resp.SeriesPreset = s.QualityPresets.SeriesPreset
			resp.AllowRequestOverride = s.QualityPresets.AllowRequestOverride
			resp.PickerPresets = append([]string{}, s.QualityPresets.PickerPresets...)
			resp.HiddenByDefault = append([]string{}, s.QualityPresets.HiddenByDefault...)
			resp.AnimeMoviePreset = s.QualityPresets.AnimeMoviePreset
			resp.AnimeSeriesPreset = s.QualityPresets.AnimeSeriesPreset
			resp.AnimeOnlyInPickers = s.QualityPresets.AnimeOnlyInPickers
			resp.IgnoreLibraryCopies = s.QualityPresets.IgnoreLibraryCopies
		}
	}
	if users := r.URL.Query()["userId"]; len(users) > 0 && h.UserSettings != nil {
		resp.Assignments = map[string]presetAssign{}
		for _, uid := range users {
			if !h.canAccessProfile(r, uid) {
				continue
			}
			if us, err := h.UserSettings.Get(uid); err == nil && us != nil && us.QualityPresets != nil {
				q := us.QualityPresets
				resp.Assignments[uid] = presetAssign{MoviePreset: q.MoviePreset, SeriesPreset: q.SeriesPreset, AnimeMoviePreset: q.AnimeMoviePreset, AnimeSeriesPreset: q.AnimeSeriesPreset, PickerPresets: q.PickerPresets, HiddenPresets: q.HiddenPresets, ShownPresets: q.ShownPresets}
			} else {
				resp.Assignments[uid] = presetAssign{}
			}
		}
	}
	presetJSON(w, http.StatusOK, resp)
}

type clientPreset struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	App       arr.App `json:"app"`
	MediaType string  `json:"mediaType"`
	// Audience is "" (every title), "anime" or "non-anime".
	Audience qualityprofiles.Audience `json:"audience,omitempty"`
}

type clientPresetSelection struct {
	// PresetID is "" when the simple ranking applies.
	PresetID string `json:"presetId"`
	Name     string `json:"name"`
	Source   string `json:"source"`
}

type clientPresetList struct {
	// Disabled: presets are switched off server-wide; nothing is offered.
	Disabled             bool           `json:"disabled,omitempty"`
	AllowRequestOverride bool           `json:"allowRequestOverride"`
	Presets              []clientPreset `json:"presets"`
	// Offered are the choices for version pickers, in the admin's order.
	// "simple" (the simple ranking) has no media type and fits both.
	Offered []clientPreset        `json:"offered"`
	Movie   clientPresetSelection `json:"movie"`
	Series  clientPresetSelection `json:"series"`
	// MovieDefault and SeriesDefault are what Movie and Series would be
	// without the preset remembered for the title: picking that preset
	// clears the memory. They equal Movie and Series when nothing is
	// remembered.
	MovieDefault  clientPresetSelection `json:"movieDefault"`
	SeriesDefault clientPresetSelection `json:"seriesDefault"`
	// Anime is set when the request named a title: whether it is anime,
	// and why. Offered and the selection then follow it.
	Anime       *bool  `json:"anime,omitempty"`
	AnimeReason string `json:"animeReason,omitempty"`
	// PreferLibraryCopies: titles a local library has play from there (the
	// "Library copy" choice) unless another preset is picked for them.
	PreferLibraryCopies bool `json:"preferLibraryCopies"`
}

// ClientList is the app-facing list (GET /api/quality-presets?userId=&clientId=):
// the presets a search can use, whether apps may pick one per search
// (the qualityPreset search parameter), and the preset each media type
// uses for the profile and device right now.
func (h *QualityPresetsHandler) ClientList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	userID := strings.TrimSpace(q.Get("userId"))
	clientID := strings.TrimSpace(q.Get("clientId"))
	if userID != "" && !h.canAccessProfile(r, userID) {
		writeJSONError(w, "profile not found", http.StatusNotFound)
		return
	}
	// A registered device only counts for a profile that uses it, so another
	// profile's device choices are not revealed. A device mediastorm does not
	// know (a Jellyfin client: jellyfin-<device>) has no choices of anyone
	// else and still picks the profile's preset remembered for it.
	if clientID != "" && (userID == "" || h.deviceOfOtherProfile(clientID, userID)) {
		clientID = ""
	}
	presets, err := h.Service.List(r.Context())
	if err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := clientPresetList{Presets: []clientPreset{}}
	byID := map[string]clientPreset{}
	for _, p := range presets {
		sum := p.Summary()
		item := clientPreset{ID: sum.ID, Name: sum.Name, App: sum.App, MediaType: sum.MediaType, Audience: sum.Audience}
		resp.Presets = append(resp.Presets, item)
		byID[item.ID] = item
	}
	titleMedia := strings.TrimSpace(q.Get("mediaType"))
	anime := false
	if (q.Get("titleId") != "" || q.Get("name") != "") && h.TitleAnime != nil && (titleMedia == "movie" || titleMedia == "series") {
		year, _ := strconv.Atoi(q.Get("year"))
		var reason string
		anime, reason = h.TitleAnime(r.Context(), titleMedia, strings.TrimSpace(q.Get("titleId")), strings.TrimSpace(q.Get("name")), year, strings.TrimSpace(q.Get("imdbId")))
		resp.Anime, resp.AnimeReason = &anime, reason
	}
	resp.Offered = []clientPreset{}
	animeOnly := false
	libraryCopy := false // the title's media type has a copy in a local library
	// The profile's own list narrows what the server offers.
	var profilePresets *models.QualityPresetSelection
	if userID != "" && h.UserSettings != nil {
		if us, err := h.UserSettings.Get(userID); err == nil && us != nil {
			profilePresets = us.QualityPresets
		}
	}
	if h.Config != nil {
		if s, err := h.Config.Load(); err == nil {
			resp.Disabled = s.QualityPresets.Disabled
			resp.PreferLibraryCopies = !s.QualityPresets.IgnoreLibraryCopies
			resp.AllowRequestOverride = s.QualityPresets.AllowRequestOverride && !s.QualityPresets.Disabled
			animeOnly = s.QualityPresets.AnimeOnlyInPickers
			offered := s.QualityPresets.PickerPresets
			if s.QualityPresets.Disabled {
				offered = nil // switched off: apps show no picker
			}
			// noLibraryCopy: the client will not play one (the Jellyfin bridge
			// for an episode numbered in another ordering than the files).
			noLibrary, _ := strconv.ParseBool(q.Get("noLibraryCopy"))
			if !s.QualityPresets.Disabled && !s.QualityPresets.IgnoreLibraryCopies && !noLibrary && h.LibraryCopy != nil && (titleMedia == "movie" || titleMedia == "series") {
				year, _ := strconv.Atoi(q.Get("year"))
				// The episode about to play when the client names one (the
				// Jellyfin bridge), else any episode of the series.
				season, _ := strconv.Atoi(q.Get("season"))
				episode, _ := strconv.Atoi(q.Get("episode"))
				absolute, _ := strconv.Atoi(q.Get("absolute"))
				titleID := strings.TrimSpace(q.Get("titleId"))
				if titleID != "" {
					titleID = canonicalPrequeueTitleID(titleMedia, titleID, strings.TrimSpace(q.Get("imdbId")), strings.TrimSpace(q.Get("tmdbId")), strings.TrimSpace(q.Get("tvdbId")))
				}
				found, err := h.LibraryCopy(r, userID, LibraryCopyQuery{MediaType: titleMedia, TitleID: titleID, Title: strings.TrimSpace(q.Get("name")), Year: year,
					IMDBID: strings.TrimSpace(q.Get("imdbId")), TMDBID: strings.TrimSpace(q.Get("tmdbId")), TVDBID: strings.TrimSpace(q.Get("tvdbId")), Season: season, Episode: episode, Absolute: absolute})
				if libraryCopy = err == nil && found != nil; libraryCopy {
					resp.Offered = append(resp.Offered, clientPreset{ID: config.QualityPresetLocal, Name: libraryCopyName, MediaType: titleMedia})
				}
			}
			for _, id := range offered {
				item, ok := byID[id]
				if id == config.QualityPresetSimple {
					item, ok = clientPreset{ID: id, Name: "Simple ranking"}, true
				}
				if ok && (resp.Anime == nil || offeredFor(item, anime, animeOnly)) && (userID == "" || profilePresets.AllowsPickerDefault(s.QualityPresets.HiddenByDefault, id)) {
					resp.Offered = append(resp.Offered, item)
				}
			}
		}
	}
	selection := func(mediaType string, app arr.App, withTitle bool) clientPresetSelection {
		if h.Select == nil {
			return clientPresetSelection{Source: "none"}
		}
		titleAnime := anime && mediaType == titleMedia
		// The title's remembered preset applies to the title's own media type.
		titleID := ""
		if withTitle && mediaType == titleMedia {
			// Remembered under the prequeue's canonical ID, whichever form
			// of the title's ID the app has.
			if raw := strings.TrimSpace(q.Get("titleId")); raw != "" {
				titleID = canonicalPrequeueTitleID(mediaType, raw, strings.TrimSpace(q.Get("imdbId")),
					strings.TrimSpace(q.Get("tmdbId")), strings.TrimSpace(q.Get("tvdbId")))
			}
		}
		id, source := h.Select(mediaType, userID, clientID, titleID, titleAnime)
		// A title a local library has plays from there unless a preset is
		// remembered for it.
		if libraryCopy && mediaType == titleMedia && source != "title" {
			return clientPresetSelection{PresetID: config.QualityPresetLocal, Name: libraryCopyName, Source: "library"}
		}
		// A missing preset, one for the other app or one for another
		// audience falls back to the simple ranking, exactly as the search does.
		if item, ok := byID[id]; ok && item.App == app && item.Audience.Allows(titleAnime) {
			return clientPresetSelection{PresetID: id, Name: item.Name, Source: source}
		}
		return clientPresetSelection{Source: source}
	}
	resp.Movie = selection("movie", arr.AppRadarr, true)
	resp.Series = selection("series", arr.AppSonarr, true)
	resp.MovieDefault = selection("movie", arr.AppRadarr, false)
	resp.SeriesDefault = selection("series", arr.AppSonarr, false)
	presetJSON(w, http.StatusOK, resp)
}

// errPresetNotOffered rejects a profile's own choice of a preset it is not
// offered.
var errPresetNotOffered = errors.New("this preset is not offered to the profile; the administrator chooses the offered presets on the Quality presets page")

// offeredFor decides whether a picker choice is shown for a title:
// anime-only presets only on anime, everything-but-anime presets never on
// anime, and the rest (every title, the simple ranking) everywhere unless
// the admin offers only anime presets on anime titles.
func offeredFor(item clientPreset, anime, animeOnly bool) bool {
	switch item.Audience {
	case qualityprofiles.AudienceAnime:
		return anime
	case qualityprofiles.AudienceNonAnime:
		return !anime
	}
	return !anime || !animeOnly
}

// Selection updates the global preset selection.
func (h *QualityPresetsHandler) Selection(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MoviePreset          *string `json:"moviePreset"`
		SeriesPreset         *string `json:"seriesPreset"`
		AllowRequestOverride *bool   `json:"allowRequestOverride"`
		// Enabled switches quality presets on or off server-wide.
		Enabled            *bool     `json:"enabled"`
		PickerPresets      *[]string `json:"pickerPresets"`
		AnimeMoviePreset   *string   `json:"animeMoviePreset"`
		AnimeSeriesPreset  *string   `json:"animeSeriesPreset"`
		AnimeOnlyInPickers *bool     `json:"animeOnlyInPickers"`
		// HiddenByDefault: offered presets profiles see only when they show
		// them themselves; entries that are not offered are dropped.
		HiddenByDefault *[]string `json:"hiddenByDefault"`
		// PreferLibraryCopies plays titles a local library has from there.
		PreferLibraryCopies *bool `json:"preferLibraryCopies"`
	}
	if !decodeStrictPresetBody(w, r, &in) {
		return
	}
	var picker []string
	if in.PickerPresets != nil {
		seen := map[string]bool{}
		for _, id := range *in.PickerPresets {
			id = strings.TrimSpace(id)
			if strings.EqualFold(id, config.QualityPresetSimple) {
				id = config.QualityPresetSimple
			} else if id != "" {
				if _, err := h.Service.Get(r.Context(), id); err != nil {
					presetError(w, err)
					return
				}
			}
			if id != "" && !seen[id] {
				seen[id] = true
				picker = append(picker, id)
			}
		}
	}
	slots := []struct {
		id    *string
		app   arr.App
		anime bool
	}{
		{in.MoviePreset, arr.AppRadarr, false}, {in.SeriesPreset, arr.AppSonarr, false},
		{in.AnimeMoviePreset, arr.AppRadarr, true}, {in.AnimeSeriesPreset, arr.AppSonarr, true},
	}
	for _, slot := range slots {
		if slot.id == nil {
			continue
		}
		if err := h.checkSlot(r.Context(), *slot.id, slot.app, slot.anime); err != nil {
			presetError(w, err)
			return
		}
	}
	var settings config.Settings
	if err := h.Config.Update(func(cur *config.Settings) error {
		settings = *cur
		if in.MoviePreset != nil {
			settings.QualityPresets.MoviePreset = strings.TrimSpace(*in.MoviePreset)
		}
		if in.SeriesPreset != nil {
			settings.QualityPresets.SeriesPreset = strings.TrimSpace(*in.SeriesPreset)
		}
		if in.AllowRequestOverride != nil {
			settings.QualityPresets.AllowRequestOverride = *in.AllowRequestOverride
		}
		if in.Enabled != nil {
			settings.QualityPresets.Disabled = !*in.Enabled
		}
		if in.PreferLibraryCopies != nil {
			settings.QualityPresets.IgnoreLibraryCopies = !*in.PreferLibraryCopies
		}
		if in.PickerPresets != nil {
			settings.QualityPresets.PickerPresets = picker
		}
		if in.AnimeMoviePreset != nil {
			settings.QualityPresets.AnimeMoviePreset = strings.TrimSpace(*in.AnimeMoviePreset)
		}
		if in.AnimeSeriesPreset != nil {
			settings.QualityPresets.AnimeSeriesPreset = strings.TrimSpace(*in.AnimeSeriesPreset)
		}
		// Only offered presets can be hidden by default; a shorter offer drops
		// the rest.
		if in.HiddenByDefault != nil || in.PickerPresets != nil {
			want := settings.QualityPresets.HiddenByDefault
			if in.HiddenByDefault != nil {
				want = *in.HiddenByDefault
			}
			var hidden []string
			seen := map[string]bool{}
			for _, id := range want {
				id = strings.TrimSpace(id)
				if strings.EqualFold(id, config.QualityPresetSimple) {
					id = config.QualityPresetSimple
				}
				if id != "" && !seen[id] && settings.QualityPresets.OffersInPicker(id) {
					seen[id] = true
					hidden = append(hidden, id)
				}
			}
			settings.QualityPresets.HiddenByDefault = hidden
		}
		if in.AnimeOnlyInPickers != nil {
			settings.QualityPresets.AnimeOnlyInPickers = *in.AnimeOnlyInPickers
		}
		*cur = settings
		return nil
	}); err != nil {
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.clearCaches()
	presetJSON(w, http.StatusOK, settings.QualityPresets)
}

// checkSelectable verifies that id is "", "simple" or a preset of app.
// checkSlot is checkSelectable for a normal or an anime slot: anime slots
// take presets for anime or for every title, normal slots presets for
// every title or for everything but anime.
func (h *QualityPresetsHandler) checkSlot(ctx context.Context, id string, app arr.App, anime bool) error {
	if err := h.checkSelectable(ctx, id, app); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" || strings.EqualFold(id, config.QualityPresetSimple) {
		return nil
	}
	p, err := h.Service.Get(ctx, id)
	if err != nil {
		return err
	}
	if anime && p.Audience == qualityprofiles.AudienceNonAnime {
		return fmt.Errorf("preset %q is for everything but anime", p.DisplayName())
	}
	if !anime && p.Audience == qualityprofiles.AudienceAnime {
		return fmt.Errorf("preset %q is for anime only; use an anime slot", p.DisplayName())
	}
	return nil
}

func (h *QualityPresetsHandler) checkSelectable(ctx context.Context, id string, app arr.App) error {
	id = strings.TrimSpace(id)
	if id == "" || strings.EqualFold(id, config.QualityPresetSimple) {
		return nil
	}
	p, err := h.Service.Get(ctx, id)
	if err != nil {
		return err
	}
	if p.App != app {
		return fmt.Errorf("preset %q is for %s, not %s", p.DisplayName(), p.App.MediaType(), app.MediaType())
	}
	return nil
}
