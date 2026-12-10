package jellyfinbridge

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/utils/language"
)

// maxUserConfigBytes bounds a posted user configuration; a real one is
// well under 4 KB.
const maxUserConfigBytes = 64 * 1024

// storedUserConfig is the user configuration a profile's Jellyfin clients
// saved (POST /Users/Configuration), with mediastorm's playback languages as
// they were right after that save.
type storedUserConfig struct {
	Configuration dto.UserConfiguration `json:"Configuration"`
	Mirrored      *PlaybackLanguages    `json:"Mirrored,omitempty"`
}

func userConfigKey(profileID string) string { return profileID + "|configuration" }

func (s *Server) storedUserConfig(profileID string) (storedUserConfig, bool) {
	if s.userConfigs == nil {
		return storedUserConfig{}, false
	}
	raw, ok := s.userConfigs.get(userConfigKey(profileID))
	if !ok {
		return storedUserConfig{}, false
	}
	stored := storedUserConfig{Configuration: *defaultUserConfiguration()}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return storedUserConfig{}, false
	}
	return stored, true
}

// playbackLanguages returns the profile's effective mediastorm playback
// languages, if the bridge can reach them.
func (s *Server) playbackLanguages(profileID string) (PlaybackLanguages, bool) {
	if s.deps.PlaybackLanguages == nil {
		return PlaybackLanguages{}, false
	}
	langs, err := s.deps.PlaybackLanguages(profileID)
	if err != nil {
		log.Printf("[jellyfin-bridge] playback languages of profile %s: %v", profileID, err)
		return PlaybackLanguages{}, false
	}
	return langs, true
}

// userConfiguration is the profile's Jellyfin user configuration: Jellyfin's
// defaults, overlaid with what its clients saved. The audio and subtitle
// languages and the subtitle mode are mediastorm's (they decide which tracks
// play), each unless it is unchanged in mediastorm since the last save, which
// then keeps the Jellyfin value that has no mediastorm equivalent ("Default"
// subtitle mode, "Any language", original language).
func (s *Server) userConfiguration(profile models.User) *dto.UserConfiguration {
	stored, saved := s.storedUserConfig(profile.ID)
	cfg := defaultUserConfiguration()
	if saved {
		*cfg = stored.Configuration
	}
	if langs, ok := s.playbackLanguages(profile.ID); ok {
		mirrored := saved && stored.Mirrored != nil
		if !mirrored || stored.Mirrored.Audio != langs.Audio {
			cfg.AudioLanguagePreference = cultureLanguage(langs.Audio)
		}
		if !mirrored || stored.Mirrored.Subtitle != langs.Subtitle {
			cfg.SubtitleLanguagePreference = cultureLanguage(langs.Subtitle)
		}
		if !mirrored || stored.Mirrored.SubtitleMode != langs.SubtitleMode {
			cfg.SubtitleMode = jellyfinSubtitleMode(langs.SubtitleMode)
		}
	}
	normalizeUserConfiguration(cfg)
	return cfg
}

// normalizeUserConfiguration replaces nulls with what Jellyfin sends.
func normalizeUserConfiguration(cfg *dto.UserConfiguration) {
	for _, list := range []*[]string{&cfg.GroupedFolders, &cfg.OrderedViews, &cfg.LatestItemsExcludes, &cfg.MyMediaExcludes} {
		if *list == nil {
			*list = []string{}
		}
	}
	if cfg.SubtitleMode == "" {
		cfg.SubtitleMode = "Default"
	}
}

// handleSetUserConfiguration stores a user configuration (POST
// /Users/Configuration?userId= and the legacy /Users/{id}/Configuration).
// Like Jellyfin, the body replaces the whole configuration; fields it leaves
// out take Jellyfin's defaults. Changed languages and subtitle mode are also
// stored as the profile's mediastorm playback settings; if that fails, the
// rest of the configuration is kept and the answer is 500.
func (s *Server) handleSetUserConfiguration(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	target := pathVar(r, "uid")
	if target == "" {
		target = queryValue(r, "userId")
	}
	if target != "" && normalizeID(target) != s.userID(p.Profile) {
		if _, ok := s.profileByUserID(target); ok {
			writeError(w, http.StatusForbidden, "User configuration update not allowed")
		} else {
			writeError(w, http.StatusNotFound, "User not found")
		}
		return
	}
	cfg := defaultUserConfiguration()
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUserConfigBytes)).Decode(cfg); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid user configuration")
		return
	}
	normalizeUserConfiguration(cfg)
	shown := s.userConfiguration(p.Profile)
	stored := storedUserConfig{Configuration: *cfg}
	var mirrorErr error
	if _, ok := s.playbackLanguages(p.Profile.ID); ok {
		// Without Mirrored the configuration shows mediastorm's languages
		// again, so a failed write is not presented as applied.
		if mirrorErr = s.mirrorPlaybackLanguages(p.Profile, shown, cfg); mirrorErr == nil {
			if langs, ok := s.playbackLanguages(p.Profile.ID); ok {
				stored.Mirrored = &langs
			}
		}
	}
	raw, err := json.Marshal(stored)
	if err != nil || !s.userConfigs.set(userConfigKey(p.Profile.ID), raw) {
		writeError(w, http.StatusInternalServerError, "Could not store the user configuration")
		return
	}
	if mirrorErr != nil {
		log.Printf("[jellyfin-bridge] store playback languages of profile %q: %v", p.Profile.Name, mirrorErr)
		writeError(w, http.StatusInternalServerError, "Could not store the playback languages")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// mirrorPlaybackLanguages stores the languages and subtitle mode a client
// changed (compared with what it was shown) as mediastorm settings, so they
// pick the tracks there too. Values without a mediastorm equivalent stay in
// the Jellyfin configuration only.
func (s *Server) mirrorPlaybackLanguages(profile models.User, shown, posted *dto.UserConfiguration) error {
	if s.deps.SetPlaybackLanguages == nil {
		return nil
	}
	var audio, subtitle, mode *string
	if !sameLanguage(shown.AudioLanguagePreference, posted.AudioLanguagePreference) {
		audio = mediastormLanguage(posted.AudioLanguagePreference)
	}
	if !sameLanguage(shown.SubtitleLanguagePreference, posted.SubtitleLanguagePreference) {
		subtitle = mediastormLanguage(posted.SubtitleLanguagePreference)
	}
	if !strings.EqualFold(shown.SubtitleMode, posted.SubtitleMode) {
		mode = mediastormSubtitleMode(posted.SubtitleMode)
	}
	if audio == nil && subtitle == nil && mode == nil {
		return nil
	}
	return s.deps.SetPlaybackLanguages(profile.ID, audio, subtitle, mode)
}

// sameLanguage compares language codes in any of their forms ("ger", "deu", "de").
func sameLanguage(a, b string) bool {
	if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) {
		return true
	}
	na, nb := language.NormalizeToCode(a), language.NormalizeToCode(b)
	return na != "" && na == nb
}

// mediastormLanguage maps a Jellyfin language preference to mediastorm's
// code; nil for values mediastorm cannot express: "OriginalLanguage", and
// "" (any language), which in mediastorm would mean the server's audio
// language or subtitles in the audio language.
func mediastormLanguage(code string) *string {
	code = strings.TrimSpace(code)
	if code == "" || strings.EqualFold(code, "OriginalLanguage") {
		return nil
	}
	if normalized := language.NormalizeToCode(code); normalized != "" {
		code = normalized
	}
	code = strings.ToLower(code)
	return &code
}

// cultureLanguage maps a mediastorm language code to the code jellyfin-web's
// language lists use (a culture's ThreeLetterISOLanguageName).
func cultureLanguage(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return ""
	}
	base, _, _ := strings.Cut(strings.ReplaceAll(code, "_", "-"), "-")
	normalized := language.NormalizeToCode(base)
	for _, c := range cultures {
		if c.TwoLetterISOLanguageName == base {
			return c.ThreeLetterISOLanguageName
		}
		for _, name := range c.ThreeLetterISOLanguageNames {
			if name == base || name == normalized {
				return c.ThreeLetterISOLanguageName
			}
		}
	}
	return code
}

// jellyfinSubtitleMode maps mediastorm's subtitle mode to Jellyfin's
// SubtitlePlaybackMode.
func jellyfinSubtitleMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "on", "always":
		return "Always"
	case "forced-only", "auto":
		return "OnlyForced"
	case "foreign-audio":
		return "Smart"
	default:
		return "None"
	}
}

// mediastormSubtitleMode maps Jellyfin's SubtitlePlaybackMode to
// mediastorm's; nil for "Default" (follow the file's default flags), which
// mediastorm has no equivalent for.
func mediastormSubtitleMode(mode string) *string {
	var out string
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "always":
		out = "on"
	case "onlyforced":
		out = "forced-only"
	case "smart":
		out = "foreign-audio"
	case "none":
		out = "off"
	default:
		return nil
	}
	return &out
}

// cultureTable lists the languages offered in the clients' language
// preferences: ISO 639-2/T code, ISO 639-2/B code (if different), ISO
// 639-1 code and English name.
const cultureTable = `afr||af|Afrikaans
sqi|alb|sq|Albanian
amh||am|Amharic
ara||ar|Arabic
hye|arm|hy|Armenian
asm||as|Assamese
aze||az|Azerbaijani
eus|baq|eu|Basque
bel||be|Belarusian
ben||bn|Bengali
bos||bs|Bosnian
bre||br|Breton
bul||bg|Bulgarian
mya|bur|my|Burmese
cat||ca|Catalan
zho|chi|zh|Chinese
hrv||hr|Croatian
ces|cze|cs|Czech
dan||da|Danish
nld|dut|nl|Dutch
eng||en|English
epo||eo|Esperanto
est||et|Estonian
fao||fo|Faroese
fil|||Filipino
fin||fi|Finnish
fra|fre|fr|French
glg||gl|Galician
kat|geo|ka|Georgian
deu|ger|de|German
ell|gre|el|Greek
guj||gu|Gujarati
hat||ht|Haitian Creole
hau||ha|Hausa
heb||he|Hebrew
hin||hi|Hindi
hun||hu|Hungarian
isl|ice|is|Icelandic
ibo||ig|Igbo
ind||id|Indonesian
gle||ga|Irish
ita||it|Italian
jpn||ja|Japanese
jav||jv|Javanese
kan||kn|Kannada
kaz||kk|Kazakh
khm||km|Khmer
kin||rw|Kinyarwanda
kir||ky|Kyrgyz
kor||ko|Korean
kur||ku|Kurdish
lao||lo|Lao
lat||la|Latin
lav||lv|Latvian
lit||lt|Lithuanian
ltz||lb|Luxembourgish
mkd|mac|mk|Macedonian
msa|may|ms|Malay
mal||ml|Malayalam
mlt||mt|Maltese
mri|mao|mi|Maori
mar||mr|Marathi
mon||mn|Mongolian
nep||ne|Nepali
nor||no|Norwegian
nob||nb|Norwegian Bokmål
nno||nn|Norwegian Nynorsk
ori||or|Odia
pus||ps|Pashto
fas|per|fa|Persian
pol||pl|Polish
por||pt|Portuguese
pan||pa|Punjabi
ron|rum|ro|Romanian
roh||rm|Romansh
rus||ru|Russian
smo||sm|Samoan
gla||gd|Scottish Gaelic
srp||sr|Serbian
sna||sn|Shona
snd||sd|Sindhi
sin||si|Sinhala
slk|slo|sk|Slovak
slv||sl|Slovenian
som||so|Somali
spa||es|Spanish
sun||su|Sundanese
swa||sw|Swahili
swe||sv|Swedish
tgl||tl|Tagalog
tgk||tg|Tajik
tam||ta|Tamil
tat||tt|Tatar
tel||te|Telugu
tha||th|Thai
bod|tib|bo|Tibetan
tur||tr|Turkish
tuk||tk|Turkmen
ukr||uk|Ukrainian
urd||ur|Urdu
uig||ug|Uyghur
uzb||uz|Uzbek
vie||vi|Vietnamese
cym|wel|cy|Welsh
fry||fy|Western Frisian
xho||xh|Xhosa
yid||yi|Yiddish
yor||yo|Yoruba
zul||zu|Zulu`

// cultures is cultureTable as Jellyfin's CultureDto list, by name.
var cultures = func() []dto.CultureDto {
	var out []dto.CultureDto
	for _, line := range strings.Split(cultureTable, "\n") {
		parts := strings.Split(strings.TrimSpace(line), "|")
		if len(parts) != 4 {
			continue
		}
		names := []string{parts[0]}
		if parts[1] != "" {
			names = append(names, parts[1])
		}
		out = append(out, dto.CultureDto{
			Name:                        parts[3],
			DisplayName:                 parts[3],
			TwoLetterISOLanguageName:    parts[2],
			ThreeLetterISOLanguageName:  parts[0],
			ThreeLetterISOLanguageNames: names,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DisplayName < out[j].DisplayName })
	return out
}()

// handleCultures serves /Localization/Cultures: the languages the clients'
// audio and subtitle language preferences offer.
func (s *Server) handleCultures(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, cultures)
}

// applyViewPreferences orders the user views as the profile's configuration
// lists them (OrderedViews; others keep their place after those) and, unless
// includeHidden is set, leaves out the ones it hides (MyMediaExcludes), as
// Jellyfin does.
func (s *Server) applyViewPreferences(r *http.Request, p *principal, items []dto.BaseItemDto) []dto.BaseItemDto {
	stored, ok := s.storedUserConfig(p.Profile.ID)
	if !ok {
		return items
	}
	cfg := stored.Configuration
	if hidden, _ := queryBool(r, "includeHidden"); !hidden && len(cfg.MyMediaExcludes) > 0 {
		excluded := map[string]bool{}
		for _, id := range cfg.MyMediaExcludes {
			excluded[normalizeID(id)] = true
		}
		kept := items[:0:0]
		for _, item := range items {
			if !excluded[normalizeID(item.ID)] {
				kept = append(kept, item)
			}
		}
		items = kept
	}
	if len(cfg.OrderedViews) > 0 {
		rank := map[string]int{}
		for i, id := range cfg.OrderedViews {
			if _, dup := rank[normalizeID(id)]; !dup {
				rank[normalizeID(id)] = i
			}
		}
		position := func(item dto.BaseItemDto) int {
			if i, ok := rank[normalizeID(item.ID)]; ok {
				return i
			}
			return len(cfg.OrderedViews)
		}
		sort.SliceStable(items, func(i, j int) bool { return position(items[i]) < position(items[j]) })
	}
	return items
}
