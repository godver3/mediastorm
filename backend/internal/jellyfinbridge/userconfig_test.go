package jellyfinbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/utils/language"
)

func TestUserConfigurationIsStored(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	me := decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/Me", tok, nil))
	if me.Configuration == nil || !me.Configuration.EnableNextEpisodeAutoPlay || me.Configuration.SubtitleMode != "Default" {
		t.Fatalf("default configuration = %+v", me.Configuration)
	}

	// jellyfin-web posts the whole configuration; left-out fields take
	// Jellyfin's defaults.
	body := map[string]any{
		"EnableNextEpisodeAutoPlay":  false,
		"SubtitleMode":               "Always",
		"SubtitleLanguagePreference": "eng",
		"OrderedViews":               []string{"a", "b"},
		"HidePlayedInLatest":         false,
		"CastReceiverId":             "F007D354",
	}
	if rec := h.do(http.MethodPost, "/Users/Configuration?userId="+me.ID, tok, body); rec.Code != http.StatusNoContent {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	got := decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/"+me.ID, tok, nil)).Configuration
	if got.EnableNextEpisodeAutoPlay || got.SubtitleMode != "Always" || got.SubtitleLanguagePreference != "eng" || got.HidePlayedInLatest ||
		len(got.OrderedViews) != 2 || got.CastReceiverID != "F007D354" || !got.RememberAudioSelections || got.MyMediaExcludes == nil {
		t.Fatalf("stored configuration = %+v", got)
	}

	// The legacy form, without the user ID in the query.
	if rec := h.do(http.MethodPost, "/Users/"+me.ID+"/Configuration", tok, map[string]any{"EnableNextEpisodeAutoPlay": true}); rec.Code != http.StatusNoContent {
		t.Fatalf("legacy save: %d", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/Users/Configuration", tok, map[string]any{"DisplayMissingEpisodes": true}); rec.Code != http.StatusNoContent {
		t.Fatalf("save without user ID: %d", rec.Code)
	}
	if got := decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/Me", tok, nil)).Configuration; !got.DisplayMissingEpisodes || got.SubtitleMode != "Default" {
		t.Fatalf("replaced configuration = %+v", got)
	}

	// Another profile's configuration is off limits; nonsense is refused.
	other := h.login("bob/Kids", "bob-pass")
	otherID := decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/Me", other, nil)).ID
	if rec := h.do(http.MethodPost, "/Users/Configuration?userId="+otherID, tok, body); rec.Code != http.StatusForbidden {
		t.Fatalf("other profile: %d", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/Users/"+deriveID(refUser, "nobody")+"/Configuration", tok, body); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown profile: %d", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/Users/Configuration", tok, "not an object"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid body: %d", rec.Code)
	}
	if got := decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/Me", other, nil)).Configuration; got.DisplayMissingEpisodes || got.SubtitleMode != "Default" {
		t.Fatalf("other profile's configuration changed: %+v", got)
	}
}

func TestUserConfigurationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	first := New(Deps{CacheDir: dir}, config.JellyfinBridgeSettings{})
	raw, _ := json.Marshal(storedUserConfig{Configuration: dto.UserConfiguration{SubtitleMode: "Smart", OrderedViews: []string{"x"}}})
	if !first.userConfigs.set(userConfigKey("profile-1"), raw) {
		t.Fatal("set refused")
	}
	_ = first.Shutdown(context.Background())

	second := New(Deps{CacheDir: dir}, config.JellyfinBridgeSettings{})
	defer second.Shutdown(context.Background())
	stored, ok := second.storedUserConfig("profile-1")
	if !ok || stored.Configuration.SubtitleMode != "Smart" || len(stored.Configuration.OrderedViews) != 1 {
		t.Fatalf("after restart: %+v %v", stored, ok)
	}
}

// fakeLanguages stands in for mediastorm's profile playback settings.
type fakeLanguages struct {
	langs PlaybackLanguages
	sets  int
}

func (f *fakeLanguages) install(s *Server) {
	s.deps.PlaybackLanguages = func(string) (PlaybackLanguages, error) { return f.langs, nil }
	s.deps.SetPlaybackLanguages = func(_ string, audio, subtitle, mode *string) error {
		f.sets++
		if audio != nil {
			f.langs.Audio = *audio
		}
		if subtitle != nil {
			f.langs.Subtitle = *subtitle
		}
		if mode != nil {
			f.langs.SubtitleMode = *mode
		}
		return nil
	}
}

func TestUserConfigurationMirrorsPlaybackLanguages(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	ms := &fakeLanguages{langs: PlaybackLanguages{Audio: "ger", SubtitleMode: "forced-only"}}
	ms.install(h.srv)
	tok := h.login("Living Room", "alice-pass")
	current := func() *dto.UserConfiguration {
		return decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/Me", tok, nil)).Configuration
	}
	save := func(cfg *dto.UserConfiguration) {
		t.Helper()
		if rec := h.do(http.MethodPost, "/Users/Configuration", tok, cfg); rec.Code != http.StatusNoContent {
			t.Fatalf("save: %d", rec.Code)
		}
	}

	// mediastorm's settings, as jellyfin-web's language lists name them.
	cfg := current()
	if cfg.AudioLanguagePreference != "deu" || cfg.SubtitleLanguagePreference != "" || cfg.SubtitleMode != "OnlyForced" {
		t.Fatalf("shown = %q %q %q", cfg.AudioLanguagePreference, cfg.SubtitleLanguagePreference, cfg.SubtitleMode)
	}

	// Saving other settings, or the same language in another form, leaves
	// mediastorm's settings alone.
	cfg.EnableNextEpisodeAutoPlay = false
	save(cfg)
	cfg.AudioLanguagePreference = "ger"
	save(cfg)
	if ms.sets != 0 {
		t.Fatalf("unchanged languages written %d times: %+v", ms.sets, ms.langs)
	}

	// Changed ones are stored in mediastorm; "Default" has no mediastorm
	// equivalent and stays in the configuration.
	cfg.AudioLanguagePreference, cfg.SubtitleLanguagePreference, cfg.SubtitleMode = "jpn", "eng", "Default"
	save(cfg)
	if ms.langs != (PlaybackLanguages{Audio: "jpn", Subtitle: "eng", SubtitleMode: "forced-only"}) {
		t.Fatalf("mediastorm settings = %+v", ms.langs)
	}
	if cfg = current(); cfg.AudioLanguagePreference != "jpn" || cfg.SubtitleLanguagePreference != "eng" || cfg.SubtitleMode != "Default" || cfg.EnableNextEpisodeAutoPlay {
		t.Fatalf("after save = %+v", cfg)
	}

	// A change made in mediastorm afterwards is what the clients see.
	ms.langs = PlaybackLanguages{Audio: "fr-CA", Subtitle: "eng", SubtitleMode: "foreign-audio"}
	if cfg = current(); cfg.AudioLanguagePreference != "fra" || cfg.SubtitleMode != "Smart" || cfg.EnableNextEpisodeAutoPlay {
		t.Fatalf("after a mediastorm change = %+v", cfg)
	}
	// Saving it back keeps the regional dub mediastorm prefers.
	sets := ms.sets
	save(cfg)
	if ms.sets != sets || ms.langs.Audio != "fr-CA" {
		t.Fatalf("regional audio language overwritten: %+v", ms.langs)
	}

	// Subtitle modes map both ways; original language is Jellyfin's only.
	cfg.SubtitleMode, cfg.AudioLanguagePreference = "None", "OriginalLanguage"
	save(cfg)
	if ms.langs.SubtitleMode != "off" || ms.langs.Audio != "fr-CA" {
		t.Fatalf("mediastorm settings = %+v", ms.langs)
	}
	if cfg = current(); cfg.SubtitleMode != "None" || cfg.AudioLanguagePreference != "OriginalLanguage" {
		t.Fatalf("after save = %+v", cfg)
	}
}

func TestUserConfigurationLanguageEdgeCases(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	ms := &fakeLanguages{langs: PlaybackLanguages{Audio: "eng", Subtitle: "eng", SubtitleMode: "on"}}
	ms.install(h.srv)
	tok := h.login("Living Room", "alice-pass")
	current := func() *dto.UserConfiguration {
		return decode[dto.UserDto](t, h.do(http.MethodGet, "/Users/Me", tok, nil)).Configuration
	}
	save := func(cfg *dto.UserConfiguration, want int) {
		t.Helper()
		if rec := h.do(http.MethodPost, "/Users/Configuration", tok, cfg); rec.Code != want {
			t.Fatalf("save: %d, want %d", rec.Code, want)
		}
	}

	// jellyfin-web stores the ISO 639-2/T code; tracks are often tagged
	// with the B code, and both must pick the same track.
	cfg := current()
	cfg.AudioLanguagePreference = "slk"
	save(cfg, http.StatusNoContent)
	if ms.langs.Audio != "slk" || !language.HasPreferredLanguage("slo", ms.langs.Audio) {
		t.Fatalf("audio language %q does not match a track tagged slo", ms.langs.Audio)
	}
	if cfg = current(); cfg.AudioLanguagePreference != "slk" {
		t.Fatalf("shown audio language = %q", cfg.AudioLanguagePreference)
	}

	// "Any language" has no mediastorm equivalent: it stays in the
	// configuration and leaves mediastorm's subtitle language alone.
	sets := ms.sets
	cfg.SubtitleLanguagePreference, cfg.SubtitleMode = "", "Default"
	save(cfg, http.StatusNoContent)
	if ms.sets != sets || ms.langs.Subtitle != "eng" || ms.langs.SubtitleMode != "on" {
		t.Fatalf("mediastorm settings changed: %+v", ms.langs)
	}
	if cfg = current(); cfg.SubtitleLanguagePreference != "" || cfg.SubtitleMode != "Default" {
		t.Fatalf("after save = %q %q", cfg.SubtitleLanguagePreference, cfg.SubtitleMode)
	}

	// A change of one setting in mediastorm shows up without discarding the
	// Jellyfin-only choices of the others.
	ms.langs.Audio = "deu"
	if cfg = current(); cfg.AudioLanguagePreference != "deu" || cfg.SubtitleLanguagePreference != "" || cfg.SubtitleMode != "Default" {
		t.Fatalf("after a mediastorm audio change = %q %q %q", cfg.AudioLanguagePreference, cfg.SubtitleLanguagePreference, cfg.SubtitleMode)
	}

	// A failed write to mediastorm is reported and not shown as applied;
	// the rest of the configuration is kept.
	h.srv.deps.SetPlaybackLanguages = func(string, *string, *string, *string) error { return errors.New("disk full") }
	cfg.AudioLanguagePreference, cfg.EnableNextEpisodeAutoPlay = "jpn", false
	save(cfg, http.StatusInternalServerError)
	if cfg = current(); cfg.AudioLanguagePreference != "deu" || cfg.SubtitleMode != "Always" || cfg.EnableNextEpisodeAutoPlay {
		t.Fatalf("after a failed language write = %q %q autoplay=%v", cfg.AudioLanguagePreference, cfg.SubtitleMode, cfg.EnableNextEpisodeAutoPlay)
	}
}

func TestLocalizationCultures(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	list := decode[[]dto.CultureDto](t, h.do(http.MethodGet, "/Localization/Cultures", tok, nil))
	if len(list) < 50 {
		t.Fatalf("only %d cultures", len(list))
	}
	var german *dto.CultureDto
	for i := range list {
		if i > 0 && list[i-1].DisplayName > list[i].DisplayName {
			t.Fatalf("not sorted by name: %q before %q", list[i-1].DisplayName, list[i].DisplayName)
		}
		if list[i].TwoLetterISOLanguageName == "de" {
			german = &list[i]
		}
	}
	if german == nil || german.DisplayName != "German" || german.ThreeLetterISOLanguageName != "deu" ||
		len(german.ThreeLetterISOLanguageNames) != 2 || german.ThreeLetterISOLanguageNames[1] != "ger" {
		t.Fatalf("German = %+v", german)
	}
	for _, code := range []string{"en", "fr-CA", "ger", "dut", "chi", "xx"} {
		want := map[string]string{"en": "eng", "fr-CA": "fra", "ger": "deu", "dut": "nld", "chi": "zho", "xx": "xx"}[code]
		if got := cultureLanguage(code); got != want {
			t.Fatalf("cultureLanguage(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestUserViewsFollowConfiguration(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	ids := func(path string) []string {
		views := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, path, tok, nil))
		out := make([]string, 0, len(views.Items))
		for _, v := range views.Items {
			out = append(out, v.ID)
		}
		return out
	}
	all := ids("/UserViews")
	if len(all) < 3 {
		t.Fatalf("need three views, have %d", len(all))
	}
	// Last view first, then the second; the first is hidden from My Media.
	ordered := []string{all[len(all)-1], all[1]}
	if rec := h.do(http.MethodPost, "/Users/Configuration", tok, map[string]any{"OrderedViews": ordered, "MyMediaExcludes": []string{all[0]}}); rec.Code != http.StatusNoContent {
		t.Fatalf("save: %d", rec.Code)
	}
	got := ids("/UserViews")
	if len(got) != len(all)-1 || got[0] != ordered[0] || got[1] != ordered[1] {
		t.Fatalf("views = %v, want %v first and without %s", got, ordered, all[0])
	}
	for _, id := range got {
		if id == all[0] {
			t.Fatal("excluded view listed")
		}
	}
	withHidden := ids("/UserViews?includeHidden=true")
	if len(withHidden) != len(all) || withHidden[0] != ordered[0] || withHidden[1] != ordered[1] || withHidden[2] != all[0] {
		t.Fatalf("views with hidden = %v", withHidden)
	}
}
