package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/internal/arr"
	"novastream/models"
	"novastream/services/qualityprofiles"
	"novastream/utils/filter"
	"novastream/utils/language"
)

// QualityPresetProvider returns compiled quality presets.
type QualityPresetProvider interface {
	Active(ctx context.Context, id string) (*qualityprofiles.Active, error)
}

// SetQualityPresetProvider enables quality presets.
func (s *Service) SetQualityPresetProvider(p QualityPresetProvider) {
	s.presets = p
}

// TitlePresetProvider returns the preset a profile last picked for a title
// on a device ("" when none).
type TitlePresetProvider interface {
	TitlePreset(ctx context.Context, userID, clientID, contentID string) (string, error)
}

// SetTitlePresetProvider enables the per-title preset memory.
func (s *Service) SetTitlePresetProvider(p TitlePresetProvider) {
	s.titlePresets = p
}

// titlePreset returns the preset the profile last picked for the search's
// title on the search's device. It counts only while it could still be
// picked: the server offers it, the profile's picker list allows it and it
// exists.
func (s *Service) titlePreset(opts SearchOptions, settings config.Settings) (QualityPresetSelection, bool) {
	titleID := strings.TrimSpace(opts.PresetTitleID)
	if titleID == "" {
		titleID = strings.TrimSpace(opts.TitleID)
	}
	if s.titlePresets == nil || opts.UserID == "" || titleID == "" {
		return QualityPresetSelection{}, false
	}
	if u, ok := s.presets.(interface{ InUse(context.Context) bool }); s.presets == nil || (ok && !u.InUse(context.Background())) {
		// No presets: nothing to remember (and no lookup per search).
		return QualityPresetSelection{}, false
	}
	id, err := s.titlePresets.TitlePreset(context.Background(), opts.UserID, opts.ClientID, titleID)
	if err != nil || strings.TrimSpace(id) == "" {
		return QualityPresetSelection{}, false
	}
	id = strings.TrimSpace(id)
	if !settings.QualityPresets.AllowsRequestPreset(id) || !s.profileAllowsPreset(opts.UserID, id, settings) || !s.presetFitsMedia(id, opts.MediaType) {
		return QualityPresetSelection{}, false
	}
	return QualityPresetSelection{PresetID: normalizePresetID(id), Source: "title"}, true
}

// presetFitsMedia reports whether a remembered preset still exists and is
// for the search's app: one of the other app would only fall back to the
// simple ranking, so the next level decides instead.
func (s *Service) presetFitsMedia(id, mediaType string) bool {
	id = normalizePresetID(id)
	if id == "" || s.presets == nil {
		return true
	}
	active, err := s.presets.Active(context.Background(), id)
	if errors.Is(err, qualityprofiles.ErrNotFound) {
		return false
	}
	return err != nil || strings.TrimSpace(mediaType) == "" || active.App == arr.AppForMediaType(mediaType)
}

func normalizePresetID(v string) string {
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, config.QualityPresetSimple) {
		return ""
	}
	return v
}

func isMovieSearch(opts SearchOptions) bool {
	return strings.EqualFold(strings.TrimSpace(opts.MediaType), "movie")
}

// QualityPresetSelection explains which preset a search uses.
type QualityPresetSelection struct {
	PresetID string `json:"presetId"`
	// Source is request, title, device, profile, global or none; anime
	// slots add "-anime" (device-anime, profile-anime, global-anime).
	Source string `json:"source"`
}

// SelectQualityPreset resolves the preset for a search: the request (when
// allowed), then the preset last picked for the title, then, for anime titles, the anime slots of the device, the
// profile and the server, then the normal slots of the device, the profile
// and the server for the media type. An empty PresetID means the simple
// ranking settings.
func (s *Service) SelectQualityPreset(opts SearchOptions, settings config.Settings) QualityPresetSelection {
	if settings.QualityPresets.Disabled {
		return QualityPresetSelection{Source: "disabled"}
	}
	// "Library copy" is not a ranking: a search for such a title ranks as
	// without a request.
	if req := strings.TrimSpace(opts.QualityPreset); !strings.EqualFold(req, config.QualityPresetLocal) && settings.QualityPresets.AllowsRequestPreset(req) && s.profileAllowsPreset(opts.UserID, req, settings) {
		return QualityPresetSelection{PresetID: normalizePresetID(req), Source: "request"}
	}
	if sel, ok := s.titlePreset(opts, settings); ok {
		return sel
	}
	// Anime looks for an anime preset at every level before any normal
	// one, so a device's normal series preset does not override the anime
	// preset for anime.
	if opts.IsAnime {
		if sel, ok := s.selectPresetSlot(opts, settings, true); ok {
			return sel
		}
	}
	if sel, ok := s.selectPresetSlot(opts, settings, false); ok {
		return sel
	}
	return QualityPresetSelection{Source: "none"}
}

// Errors for a qualityPreset a search asked for.
var (
	ErrQualityPresetUnknown    = errors.New("unknown quality preset")
	ErrQualityPresetNotAllowed = errors.New("this quality preset may not be requested for a single search")
	ErrQualityPresetWrongApp   = errors.New("this quality preset is for the other media type")
)

// CheckRequestedPreset tells a client up front why the preset it asked for
// would not be used, instead of silently ranking with another one.
func (s *Service) CheckRequestedPreset(ctx context.Context, opts SearchOptions) error {
	req := strings.TrimSpace(opts.QualityPreset)
	if req == "" || strings.EqualFold(req, config.QualityPresetLocal) {
		return nil // the library copy: the search ranks as without a request
	}
	settings, err := s.cfg.Load()
	if err != nil {
		return nil // the search itself will report it
	}
	if settings.QualityPresets.Disabled {
		return nil // switched off: the search ignores it and ranks simply
	}
	if !strings.EqualFold(req, config.QualityPresetSimple) {
		if s.presets == nil {
			return ErrQualityPresetUnknown
		}
		active, err := s.presets.Active(ctx, req)
		if err != nil {
			return fmt.Errorf("%w %q", ErrQualityPresetUnknown, req)
		}
		// A Radarr preset cannot rank a series search (nor the other way
		// round): the search would fall back to the simple ranking.
		if opts.MediaType != "" && active.App != arr.AppForMediaType(opts.MediaType) {
			return fmt.Errorf("%w: %q is a %s preset", ErrQualityPresetWrongApp, active.Name, active.App)
		}
	}
	if !settings.QualityPresets.AllowsRequestPreset(req) || !s.profileAllowsPreset(opts.UserID, req, settings) {
		return ErrQualityPresetNotAllowed
	}
	return nil
}

// presetDeleted reports whether a device or profile choice names a preset
// that no longer exists. Such a choice is skipped so the next level (profile,
// then server) decides; deleting a preset clears only the server's choices.
func (s *Service) presetDeleted(id string) bool {
	id = normalizePresetID(id)
	if id == "" || s.presets == nil {
		return false
	}
	_, err := s.presets.Active(context.Background(), id)
	return errors.Is(err, qualityprofiles.ErrNotFound)
}

// profileAllowsPreset reports whether a profile's picker list permits a
// preset picked for a single search.
func (s *Service) profileAllowsPreset(userID, id string, settings config.Settings) bool {
	if userID == "" {
		return true
	}
	var sel *models.QualityPresetSelection
	if s.userSettings != nil {
		if us, err := s.userSettings.Get(userID); err == nil && us != nil {
			sel = us.QualityPresets
		}
	}
	return sel.AllowsPickerDefault(settings.QualityPresets.HiddenByDefault, id)
}

// selectPresetSlot walks device, profile and server for the normal or the
// anime slot of the search's media type.
func (s *Service) selectPresetSlot(opts SearchOptions, settings config.Settings, anime bool) (QualityPresetSelection, bool) {
	movie := isMovieSearch(opts)
	suffix := ""
	if anime {
		suffix = "-anime"
	}
	pick := func(normalMovie, normalSeries, animeMovie, animeSeries *string) *string {
		switch {
		case anime && movie:
			return animeMovie
		case anime:
			return animeSeries
		case movie:
			return normalMovie
		}
		return normalSeries
	}
	if opts.ClientID != "" && s.clientSettings != nil {
		if cs, err := s.clientSettings.Get(opts.ClientID, opts.UserID); err == nil && cs != nil {
			if v := pick(cs.QualityPresetMovie, cs.QualityPresetSeries, cs.QualityPresetAnimeMovie, cs.QualityPresetAnimeSeries); v != nil && !s.presetDeleted(*v) {
				return QualityPresetSelection{PresetID: normalizePresetID(*v), Source: "device" + suffix}, true
			}
		}
	}
	if opts.UserID != "" && s.userSettings != nil {
		if us, err := s.userSettings.Get(opts.UserID); err == nil && us != nil && us.QualityPresets != nil {
			q := us.QualityPresets
			if v := pick(q.MoviePreset, q.SeriesPreset, q.AnimeMoviePreset, q.AnimeSeriesPreset); v != nil && !s.presetDeleted(*v) {
				return QualityPresetSelection{PresetID: normalizePresetID(*v), Source: "profile" + suffix}, true
			}
		}
	}
	qp := settings.QualityPresets
	global := *pick(&qp.MoviePreset, &qp.SeriesPreset, &qp.AnimeMoviePreset, &qp.AnimeSeriesPreset)
	if strings.TrimSpace(global) == "" {
		return QualityPresetSelection{}, false
	}
	return QualityPresetSelection{PresetID: normalizePresetID(global), Source: "global" + suffix}, true
}

// resolveQualityPreset loads the preset a search uses, or nil for the
// simple ranking. A missing or broken preset falls back to the simple
// ranking so search keeps working.
func (s *Service) resolveQualityPreset(ctx context.Context, opts SearchOptions, settings config.Settings) *qualityprofiles.Active {
	if s.presets == nil {
		return nil
	}
	sel := s.SelectQualityPreset(opts, settings)
	if sel.PresetID == "" {
		return nil
	}
	active, err := s.presets.Active(ctx, sel.PresetID)
	if err != nil {
		log.Printf("[quality-preset] %s preset %q unavailable, using simple ranking: %v", sel.Source, sel.PresetID, err)
		return nil
	}
	if want := arr.AppForMediaType(opts.MediaType); active.App != want {
		log.Printf("[quality-preset] preset %q is a %s preset but the search is for %s; using simple ranking", active.Name, active.App, opts.MediaType)
		return nil
	}
	if !active.Audience.Allows(opts.IsAnime) {
		log.Printf("[quality-preset] preset %q is for audience %q but the title is anime=%v; using simple ranking", active.Name, active.Audience, opts.IsAnime)
		return nil
	}
	return active
}

// presetChain is the preset a search ranks with, followed by its fallbacks
// (each tried when the one before passes nothing). simple says whether the
// simple ranking comes after the last of them. A fallback that is gone, is
// for the other app or does not fit the title ends the chain.
func (s *Service) presetChain(ctx context.Context, active *qualityprofiles.Active, opts SearchOptions) (chain []*qualityprofiles.Active, simple bool) {
	chain = []*qualityprofiles.Active{active}
	seen := map[string]bool{active.PresetID: true}
	for cur := active; len(chain) <= qualityprofiles.MaxFallbacks; {
		next := strings.TrimSpace(cur.Fallback)
		switch {
		case next == "":
			return chain, false
		case strings.EqualFold(next, qualityprofiles.SimpleFallback):
			return chain, true
		case seen[next] || s.presets == nil:
			return chain, false
		}
		a, err := s.presets.Active(ctx, next)
		if err != nil {
			log.Printf("[quality-preset] fallback of %q unavailable: %v", cur.Name, err)
			return chain, false
		}
		if a.App != active.App || !a.Audience.Allows(opts.IsAnime) {
			log.Printf("[quality-preset] fallback %q of %q does not fit this search (app %s, audience %q, anime=%v)", a.Name, cur.Name, a.App, a.Audience, opts.IsAnime)
			return chain, false
		}
		seen[a.PresetID] = true
		chain = append(chain, a)
		cur = a
	}
	return chain, false
}

// logPresetFallback reports that a fallback ranked a search.
func logPresetFallback(opts SearchOptions, from *qualityprofiles.Active, to string) {
	log.Printf("[quality-preset] %q passed nothing for query=%q user=%q; using fallback %s", from.Name, opts.Query, opts.UserID, to)
}

// scoreWithPresetChain scores with the search's preset and, while nothing
// passes, with its fallback presets. simple says that nothing passed and
// the simple ranking comes next.
func (s *Service) scoreWithPresetChain(active *qualityprofiles.Active, detailed []filter.FilteredResult, opts SearchOptions, servicePriority config.StreamingServicePriority) (passed, filtered []models.ScoredNZBResult, simple bool) {
	chain, toSimple := s.presetChain(context.Background(), active, opts)
	var firstFiltered []models.ScoredNZBResult
	for i, preset := range chain {
		if i > 0 {
			logPresetFallback(opts, chain[i-1], fmt.Sprintf("%q", preset.Name))
		}
		passed, filtered = s.scoreWithPreset(preset, detailed, opts, servicePriority)
		if len(passed) > 0 {
			return passed, filtered, false
		}
		if i == 0 {
			firstFiltered = filtered
		}
	}
	if toSimple {
		logPresetFallback(opts, chain[len(chain)-1], "the simple ranking")
	}
	// Nothing passed: the search's own preset says why.
	return nil, firstFiltered, toSimple
}

// rankWithPresetChain is rankWithPreset with the preset's fallbacks.
func (s *Service) rankWithPresetChain(ctx context.Context, active *qualityprofiles.Active, results []models.NZBResult, opts SearchOptions, servicePriority config.StreamingServicePriority) (ranked []models.NZBResult, simple bool) {
	chain, toSimple := s.presetChain(ctx, active, opts)
	for i, preset := range chain {
		if i > 0 {
			logPresetFallback(opts, chain[i-1], fmt.Sprintf("%q", preset.Name))
		}
		if ranked, _ = s.rankWithPreset(preset, results, opts, servicePriority); len(ranked) > 0 {
			return ranked, false
		}
	}
	if toSimple {
		logPresetFallback(opts, chain[len(chain)-1], "the simple ranking")
	}
	return nil, toSimple
}

// withoutPreset makes a search rank with the simple ranking, the last
// fallback of a preset that passed nothing.
func withoutPreset(opts SearchOptions) SearchOptions {
	opts.activePreset, opts.presetResolved = nil, true
	return opts
}

// withQualityPreset resolves the preset once and records it on the options.
func (s *Service) withQualityPreset(ctx context.Context, opts SearchOptions, settings config.Settings) SearchOptions {
	if !opts.presetResolved {
		opts.activePreset = s.resolveQualityPreset(ctx, opts, settings)
		opts.presetResolved = true
	}
	return opts
}

// presetCacheKey distinguishes cached rankings per preset version.
func presetCacheKey(a *qualityprofiles.Active) string {
	if a == nil {
		return ""
	}
	return "|preset:" + a.PresetID + "@" + strconv.FormatInt(a.UpdatedAt.UnixNano(), 36)
}

// withoutPreferences applies preset mode to a filter bundle: preference
// filters are dropped and only the adaptive device caps remain.
func (b effectiveFilterBundle) withoutPreferences() effectiveFilterBundle {
	out := effectiveFilterBundle{caps: b.caps}
	out.Default = b.Default.WithoutPreferences()
	b.caps.ApplyTo(&out.Default)
	out.Debrid, out.Usenet = out.Default, out.Default
	return out
}

func presetReleaseContext(opts SearchOptions) arr.ReleaseContext {
	return arr.ReleaseContext{
		OriginalLanguage: arr.LanguageFromCode(opts.OriginalLanguage),
		RuntimeMinutes:   opts.RuntimeMinutes,
		IsAnime:          opts.IsAnime,
		EpisodeTitles:    nonEmpty(opts.EpisodeTitle),
	}
}

// languagesFromAttribute converts an indexer or scraper language list
// (ISO codes, names or flag emojis, separated by , / | +) to languages.
func languagesFromAttribute(v string) []arr.Language {
	var out []arr.Language
	for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '/' || r == '|' || r == '+' || r == ';' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		l := arr.LanguageFromCode(part)
		if l == arr.LanguageUnknown {
			if code := language.NormalizeToCode(part); code != "" && code != "mul" {
				l = arr.LanguageFromCode(code)
			}
		}
		if l != arr.LanguageUnknown && l != "" {
			dup := false
			for _, x := range out {
				if x == l {
					dup = true
				}
			}
			if !dup {
				out = append(out, l)
			}
		}
	}
	return out
}

func onlyUnknown(langs []arr.Language) bool {
	return len(langs) == 0 || (len(langs) == 1 && langs[0] == arr.LanguageUnknown)
}

// presetRelease builds the evaluated release for a search result.
func presetRelease(active *qualityprofiles.Active, r models.NZBResult, rc arr.ReleaseContext) arr.Release {
	rel := arr.Parse(active.App, r.Title)
	rel.Size = r.SizeBytes
	switch r.ServiceType {
	case models.ServiceTypeUsenet:
		rel.Protocol = arr.ProtocolUsenet
	case models.ServiceTypeDebrid:
		rel.Protocol = arr.ProtocolTorrent
	}
	if v, err := strconv.Atoi(strings.TrimSpace(r.Attributes["seeders"])); err == nil {
		rel.Seeders = &v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(r.Attributes["peers"])); err == nil {
		rel.Peers = &v
	} else if v, err := strconv.Atoi(strings.TrimSpace(r.Attributes["leechers"])); err == nil {
		rel.Peers = &v
	}
	rel.PublishDate = r.PublishDate
	if r.EpisodeCount > 1 {
		rel.EpisodeCount = r.EpisodeCount
		// Size limits and the preferred size apply to the whole pack; some
		// scrapers report the size of the one file that plays.
		if r.SizePerFile {
			rel.Size = r.SizeBytes * int64(r.EpisodeCount)
		}
	}
	ctx := rc
	// Like *arr, languages an indexer reports replace the parsed ones;
	// scraper-derived language guesses only fill in when the release name
	// carries no language tag.
	if v := r.Attributes["language"]; v != "" {
		ctx.ProvidedLanguages = languagesFromAttribute(v)
	} else if onlyUnknown(rel.Languages) {
		if v := r.Attributes["languages"]; v != "" {
			ctx.ProvidedLanguages = languagesFromAttribute(v)
		}
	}
	return active.Evaluator.Prepare(rel, ctx)
}
