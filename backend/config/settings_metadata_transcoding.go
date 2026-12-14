package config

import (
	"encoding/json"
	"strings"

	"novastream/internal/stealthproxy"
)

// IndexerUserAgent returns the User-Agent override configured for the named
// indexer, or "" when none is set.
func (s Settings) IndexerUserAgent(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	for _, idx := range s.Indexers {
		if strings.EqualFold(strings.TrimSpace(idx.Name), name) {
			return strings.TrimSpace(idx.UserAgent)
		}
	}
	return ""
}

// StealthProxyForIndexer returns the stealth proxy endpoint to route the named
// indexer's usenet traffic through, or "" when the indexer did not opt in (or is
// unknown). An opted-in indexer always yields a non-empty endpoint — the
// configured ProxyURL, else the built-in managed endpoint — so routing never
// falls back to a direct connection (the kill switch is enforced at the call
// sites, which fail when this endpoint cannot be used).
func (s Settings) StealthProxyForIndexer(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	for _, idx := range s.Indexers {
		if strings.EqualFold(strings.TrimSpace(idx.Name), name) {
			if idx.StealthProxy {
				return s.EffectiveStealthProxyURL()
			}
			return ""
		}
	}
	return ""
}

// EffectiveStealthProxyURL is the stealth-proxy endpoint in effect: the
// configured ProxyURL when set, otherwise the built-in managed endpoint.
func (s Settings) EffectiveStealthProxyURL() string {
	if u := strings.TrimSpace(s.UsenetStealth.ProxyURL); u != "" {
		return u
	}
	return stealthproxy.DefaultEndpoint()
}

// StealthProxyEnabled reports whether any indexer opted into stealth routing.
// This is the master switch mediastorm uses to decide whether to run the
// built-in proxy process.
func (s Settings) StealthProxyEnabled() bool {
	for _, idx := range s.Indexers {
		if idx.StealthProxy {
			return true
		}
	}
	return false
}

// ManageBuiltInStealthProxy reports whether mediastorm should run its own proxy
// process: the feature is enabled and the effective endpoint is loopback (a
// remote ProxyURL means the operator runs their own proxy).
func (s Settings) ManageBuiltInStealthProxy() bool {
	return s.StealthProxyEnabled() && stealthproxy.IsLoopback(s.EffectiveStealthProxyURL())
}

type TorrentScraperConfig struct {
	Name              string            `json:"name"`    // "Torrentio", "Prowlarr", "Jackett", "Zilean", "AIOStreams", "PenguPlay", "Nyaa", "Comet", "MediaFusion", "Internet Archive"
	Type              string            `json:"type"`    // "torrentio", "prowlarr", "jackett", "zilean", "aiostreams", "stremio-direct", "nyaa", "comet", "mediafusion", "internetarchive"
	URL               string            `json:"url"`     // For Prowlarr/Jackett/Zilean/Stremio addons/Nyaa/Internet Archive (full URL with config token if needed)
	APIKey            string            `json:"apiKey"`  // For Prowlarr/Jackett
	Options           string            `json:"options"` // For Torrentio: URL path options (e.g., "sort=qualitysize|qualityfilter=480p,scr,cam")
	Enabled           bool              `json:"enabled"`
	SkipNameFiltering bool              `json:"skipNameFiltering"` // Trust this source instead of inferring media identity from release names.
	Config            map[string]string `json:"config,omitempty"`  // Scraper-specific config
	AllowedProfiles   []string          `json:"allowedProfiles,omitempty"`
}

type MetadataSettings struct {
	TVDBAPIKey       string   `json:"tvdbApiKey"`
	TMDBAPIKey       string   `json:"tmdbApiKey"`
	AIProvider       string   `json:"aiProvider,omitempty"`
	AIAPIKey         string   `json:"aiApiKey,omitempty"`
	AIModel          string   `json:"aiModel,omitempty"`
	AIBaseURL        string   `json:"aiBaseUrl,omitempty"`
	GeminiAPIKey     string   `json:"geminiApiKey,omitempty"`
	Language         []string `json:"language"`
	PrimaryLanguage  string   `json:"primaryLanguage"`
	AllowAdultSearch bool     `json:"allowAdultSearch"`
}

func normalizeMetadataLanguages(languages []string) []string {
	seen := make(map[string]bool, len(languages))
	out := make([]string, 0, len(languages))
	for _, lang := range languages {
		lang = strings.TrimSpace(lang)
		if lang == "" {
			continue
		}
		key := strings.ToLower(lang)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, lang)
	}
	if len(out) == 0 {
		return []string{"eng"}
	}
	return out
}

// EffectivePrimaryLanguage returns the configured primary metadata language.
func (m MetadataSettings) EffectivePrimaryLanguage() string {
	languages := normalizeMetadataLanguages(m.Language)
	primary := strings.TrimSpace(m.PrimaryLanguage)
	if primary == "" {
		return languages[0]
	}
	for _, lang := range languages {
		if strings.EqualFold(lang, primary) {
			return lang
		}
	}
	return languages[0]
}

func (m *MetadataSettings) NormalizeLanguages() {
	m.Language = normalizeMetadataLanguages(m.Language)
	primary := strings.TrimSpace(m.PrimaryLanguage)
	if primary == "" {
		m.PrimaryLanguage = m.Language[0]
		return
	}
	for _, lang := range m.Language {
		if strings.EqualFold(lang, primary) {
			m.PrimaryLanguage = lang
			return
		}
	}
	m.PrimaryLanguage = m.Language[0]
}

func normalizeAIProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "none":
		return ""
	case "ollama":
		return "ollama"
	case "gemini", "google", "google-gemini":
		return "gemini"
	case "openai", "chatgpt", "gpt":
		return "openai"
	case "anthropic", "claude":
		return "anthropic"
	case "openrouter", "open-router":
		return "openrouter"
	case "nanogpt", "nano-gpt", "nano_gpt":
		return "nanogpt"
	case "linkapi", "link-api", "link_api":
		return "linkapi"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

// NormalizeAISettings keeps the newer provider-agnostic AI settings and the
// legacy geminiApiKey field in sync for older saved configs and clients.
func (m *MetadataSettings) NormalizeAISettings() {
	m.AIProvider = normalizeAIProvider(m.AIProvider)
	if m.AIProvider == "" && strings.TrimSpace(m.AIAPIKey) == "" && strings.TrimSpace(m.GeminiAPIKey) != "" {
		m.AIProvider = "gemini"
		m.AIAPIKey = m.GeminiAPIKey
	}
	if strings.TrimSpace(m.AIProvider) == "" && strings.TrimSpace(m.AIAPIKey) != "" {
		m.AIProvider = "gemini"
	}
	if m.AIProvider == "gemini" && strings.TrimSpace(m.AIAPIKey) != "" {
		m.GeminiAPIKey = m.AIAPIKey
	}
}

type CacheSettings struct {
	Directory        string `json:"directory"`
	MetadataTTLHours int    `json:"metadataTtlHours"`
}

// LogConfig represents logging configuration (for altmount compatibility)
type LogConfig struct {
	File       string `json:"file"`
	Level      string `json:"level"`
	MaxSize    int    `json:"maxSize"`
	MaxAge     int    `json:"maxAge"`
	MaxBackups int    `json:"maxBackups"`
	Compress   bool   `json:"compress"`
}

// TranscodingSwitch is one of the Jellyfin bridge's "Disable … Transcoding"
// choices: inherit (the server-wide setting, the default), on (transcoding
// disabled for Jellyfin apps) or off (allowed for them, also when the
// server-wide setting disables it). The switch was a boolean before, so it is
// always stored as one (on is true, inherit and off false); off is recorded in
// a separate allow… key (see JellyfinBridgeSettings.MarshalJSON). Settings
// saved by older versions read as before, and an older version still loads
// these settings (it reads off as inherit).
type TranscodingSwitch string

const (
	TranscodingInherit TranscodingSwitch = "inherit"
	TranscodingOn      TranscodingSwitch = "on"
	TranscodingOff     TranscodingSwitch = "off"
)

// UnmarshalJSON reads a switch, or the boolean of older settings.
func (s *TranscodingSwitch) UnmarshalJSON(data []byte) error {
	var old bool
	if json.Unmarshal(data, &old) == nil {
		*s = TranscodingInherit
		if old {
			*s = TranscodingOn
		}
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*s = TranscodingSwitch(strings.ToLower(strings.TrimSpace(value))).normalized()
	return nil
}

// MarshalJSON writes on as true and inherit and off as false; off is kept by
// the allow… keys JellyfinBridgeSettings writes next to it.
func (s TranscodingSwitch) MarshalJSON() ([]byte, error) {
	if s.normalized() == TranscodingOn {
		return []byte("true"), nil
	}
	return []byte("false"), nil
}

type jellyfinBridgeSettingsJSON JellyfinBridgeSettings

// MarshalJSON stores an off transcoding switch as allowVideoTranscoding /
// allowAudioTranscoding, so the switches themselves stay booleans that older
// versions can decode.
func (s JellyfinBridgeSettings) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		jellyfinBridgeSettingsJSON
		AllowVideoTranscoding bool `json:"allowVideoTranscoding,omitempty"`
		AllowAudioTranscoding bool `json:"allowAudioTranscoding,omitempty"`
		// For older versions, which read only the boolean.
		AutoAvoidVideoTranscoding bool `json:"autoAvoidVideoTranscoding"`
	}{
		jellyfinBridgeSettingsJSON(s),
		s.DisableVideoTranscoding.normalized() == TranscodingOff,
		s.DisableAudioTranscoding.normalized() == TranscodingOff,
		s.AvoidVideoTranscoding.normalized() != PreferenceOff,
	})
}

// UnmarshalJSON reads the allow… keys back into an off switch. A switch
// that is on wins, and "off" given as the switch itself (the admin form)
// is read as off too.
func (s *JellyfinBridgeSettings) UnmarshalJSON(data []byte) error {
	aux := struct {
		*jellyfinBridgeSettingsJSON
		AllowVideoTranscoding     bool              `json:"allowVideoTranscoding"`
		AllowAudioTranscoding     bool              `json:"allowAudioTranscoding"`
		AvoidVideoTranscoding     *PreferenceSwitch `json:"avoidVideoTranscoding"`
		AutoAvoidVideoTranscoding *bool             `json:"autoAvoidVideoTranscoding"`
	}{jellyfinBridgeSettingsJSON: (*jellyfinBridgeSettingsJSON)(s)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	// avoidVideoTranscoding replaced the autoAvoidVideoTranscoding boolean:
	// true inherits the server-wide setting, false is off.
	switch {
	case aux.AvoidVideoTranscoding != nil:
		s.AvoidVideoTranscoding = aux.AvoidVideoTranscoding.normalized()
	case aux.AutoAvoidVideoTranscoding != nil && !*aux.AutoAvoidVideoTranscoding:
		s.AvoidVideoTranscoding = PreferenceOff
	case aux.AutoAvoidVideoTranscoding != nil:
		s.AvoidVideoTranscoding = PreferenceInherit
	}
	if aux.AllowVideoTranscoding && s.DisableVideoTranscoding.normalized() != TranscodingOn {
		s.DisableVideoTranscoding = TranscodingOff
	}
	if aux.AllowAudioTranscoding && s.DisableAudioTranscoding.normalized() != TranscodingOn {
		s.DisableAudioTranscoding = TranscodingOff
	}
	return nil
}
