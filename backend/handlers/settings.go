package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/internal/pool"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/epg"
	"novastream/services/mdblist"
	"novastream/services/metadata"
	"novastream/services/recordings"
	user_settings "novastream/services/user_settings"
)

// PrequeueClearer can clear all prequeue entries.
type PrequeueClearer interface {
	DeleteAll()
}

// SearchCacheClearer can clear cached search results.
type SearchCacheClearer interface {
	ClearSearchCache()
}

func shouldClearPrequeueForGlobalSettingsChange(oldSettings, newSettings config.Settings) bool {
	if oldSettings.Streaming.ResolveFirstReadySource != newSettings.Streaming.ResolveFirstReadySource ||
		oldSettings.Streaming.ResolutionEndRaceEarly != newSettings.Streaming.ResolutionEndRaceEarly ||
		oldSettings.Streaming.ResolutionSettleWindowMs != newSettings.Streaming.ResolutionSettleWindowMs {
		return true
	}
	if oldSettings.Display.ShowParsedBadges != newSettings.Display.ShowParsedBadges {
		return true
	}
	if !reflect.DeepEqual(oldSettings.Filtering, newSettings.Filtering) {
		return true
	}
	if !reflect.DeepEqual(oldSettings.Ranking, newSettings.Ranking) {
		return true
	}
	if !reflect.DeepEqual(oldSettings.QualityPresets, newSettings.QualityPresets) {
		return true
	}
	return false
}

type SettingsHandler struct {
	Manager             *config.Manager
	DemoMode            bool
	PoolManager         pool.Manager
	MetadataService     *metadata.Service
	MDBListListsClient  *mdblist.ListsClient
	DebridSearchService *debrid.SearchService
	ImageHandler        *ImageHandler
	EPGService          *epg.Service
	UserSettingsService *user_settings.Service
	ClientsLister       user_settings.ClientsLister
	ClientSettingsBatch user_settings.ClientSettingsBatch
	PrequeueStore       PrequeueClearer
	SearchCache         SearchCacheClearer
	// RecordingDefaultKeepChanged is told when a save changed the default
	// keep of recordings (it applies to recordings at once).
	RecordingDefaultKeepChanged func()
}

func NewSettingsHandler(m *config.Manager) *SettingsHandler {
	return &SettingsHandler{Manager: m, DemoMode: false}
}

func NewSettingsHandlerWithDemoMode(m *config.Manager, demoMode bool) *SettingsHandler {
	return &SettingsHandler{Manager: m, DemoMode: demoMode}
}

// SetPoolManager sets the pool manager for hot reloading usenet providers
func (h *SettingsHandler) SetPoolManager(pm pool.Manager) {
	h.PoolManager = pm
}

// SetMetadataService sets the metadata service for hot reloading API keys
func (h *SettingsHandler) SetMetadataService(ms *metadata.Service) {
	h.MetadataService = ms
}

// SetMDBListListsClient sets the MDBList external-lists client for hot reloading API keys.
func (h *SettingsHandler) SetMDBListListsClient(client *mdblist.ListsClient) {
	h.MDBListListsClient = client
}

// SetDebridSearchService sets the debrid search service for hot reloading scrapers
func (h *SettingsHandler) SetDebridSearchService(ds *debrid.SearchService) {
	h.DebridSearchService = ds
}

// SetImageHandler sets the image handler for clearing image cache
func (h *SettingsHandler) SetImageHandler(ih *ImageHandler) {
	h.ImageHandler = ih
}

// SetEPGService sets the EPG service for auto-refresh when new sources are added
func (h *SettingsHandler) SetEPGService(es *epg.Service) {
	h.EPGService = es
}

// SetUserSettingsService sets the user settings service for stripping redundant overrides
func (h *SettingsHandler) SetUserSettingsService(us *user_settings.Service) {
	h.UserSettingsService = us
}

// SetClientsLister sets the clients lister for client→profile mapping
func (h *SettingsHandler) SetClientsLister(cl user_settings.ClientsLister) {
	h.ClientsLister = cl
}

// SetClientSettingsBatch sets the client settings batch service for stripping redundant overrides
func (h *SettingsHandler) SetClientSettingsBatch(cs user_settings.ClientSettingsBatch) {
	h.ClientSettingsBatch = cs
}

// SetPrequeueStore sets the prequeue store for clearing cache when display settings change
func (h *SettingsHandler) SetPrequeueStore(ps PrequeueClearer) {
	h.PrequeueStore = ps
}

// SetRecordingDefaultKeepChanged sets what a change of the recordings'
// default keep tells (the recordings service, to apply it).
func (h *SettingsHandler) SetRecordingDefaultKeepChanged(changed func()) {
	h.RecordingDefaultKeepChanged = changed
}

// normalizeRecordingDefaultKeep checks the recordings' default keep setting
// and puts it in its stored form (an empty mode is keep all).
func normalizeRecordingDefaultKeep(setting config.RecordingKeepSetting) (config.RecordingKeepSetting, error) {
	keep, err := recordings.NormalizeDefaultKeep(models.RecordingKeep{Mode: models.RecordingKeepMode(setting.Mode), N: setting.N})
	if err != nil {
		return config.RecordingKeepSetting{}, err
	}
	return config.RecordingKeepSetting{Mode: string(keep.Mode), N: keep.N}, nil
}

// SetSearchCacheClearer sets the search cache invalidator for ranking/filtering changes.
func (h *SettingsHandler) SetSearchCacheClearer(sc SearchCacheClearer) {
	h.SearchCache = sc
}

// SettingsResponse wraps config.Settings with additional runtime information.
type SettingsResponse struct {
	config.Settings
	DemoMode                   bool                                 `json:"demoMode"`
	UserEditableSettings       []string                             `json:"userEditableSettings"`
	UserEditableSettingsSchema map[string]UserEditableSettingSchema `json:"userEditableSettingsSchema"`
}

// LiveSettingsWithEffectiveURL wraps LiveSettings with a computed effective URL.
type LiveSettingsWithEffectiveURL struct {
	config.LiveSettings
	EffectivePlaylistURL string `json:"effectivePlaylistUrl,omitempty"`
}

// SettingsResponseWithLive extends SettingsResponse with computed live URL.
type SettingsResponseWithLive struct {
	SettingsResponse
	Live LiveSettingsWithEffectiveURL `json:"live"`
}

// PublicBrandingResponse exposes only display branding URLs for unauthenticated
// shells such as the dedicated /watch login page.
type PublicBrandingResponse struct {
	Branding PublicBrandingSettings `json:"branding"`
}

type PublicBrandingSettings struct {
	HomeTVImageURL     string `json:"homeTvImageUrl,omitempty"`
	HomeMobileLogoURL  string `json:"homeMobileLogoUrl,omitempty"`
	SettingsTVImageURL string `json:"settingsTvImageUrl,omitempty"`
	WebIconURL         string `json:"webIconUrl,omitempty"`
	LoadingLogoURL     string `json:"loadingLogoUrl,omitempty"`
}

type brandingSlot struct {
	FileName string
	Get      func(config.Settings) string
	Set      func(*config.Settings, string)
}

var brandingSlots = map[string]brandingSlot{
	"home-tv": {
		FileName: "home-tv",
		Get:      func(s config.Settings) string { return s.Display.Branding.HomeTVImageURL },
		Set:      func(s *config.Settings, v string) { s.Display.Branding.HomeTVImageURL = v },
	},
	"home-mobile-logo": {
		FileName: "home-mobile-logo",
		Get:      func(s config.Settings) string { return s.Display.Branding.HomeMobileLogoURL },
		Set:      func(s *config.Settings, v string) { s.Display.Branding.HomeMobileLogoURL = v },
	},
	"settings-tv": {
		FileName: "settings-tv",
		Get:      func(s config.Settings) string { return s.Display.Branding.SettingsTVImageURL },
		Set:      func(s *config.Settings, v string) { s.Display.Branding.SettingsTVImageURL = v },
	},
	"web-icon": {
		FileName: "web-icon",
		Get:      func(s config.Settings) string { return s.Display.Branding.WebIconURL },
		Set:      func(s *config.Settings, v string) { s.Display.Branding.WebIconURL = v },
	},
	"loading-logo": {
		FileName: "loading-logo",
		Get:      func(s config.Settings) string { return s.Display.Branding.LoadingLogoURL },
		Set:      func(s *config.Settings, v string) { s.Display.Branding.LoadingLogoURL = v },
	},
	// wizard-source stores the original uncropped image so the branding wizard
	// can reload and re-crop it later without re-selecting the file.
	"wizard-source": {
		FileName: "wizard-source",
		Get:      func(s config.Settings) string { return s.Display.Branding.WizardSourceURL },
		Set:      func(s *config.Settings, v string) { s.Display.Branding.WizardSourceURL = v },
	},
}

func (h *SettingsHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	s, err := h.Manager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if accountID := auth.GetAccountID(r); accountID != "" && !auth.IsMaster(r) {
		s = config.FilterLiveSettingsForAccount(s, accountID)
		s.PlexBridge = config.PlexBridgeSettings{} // names other people's Plex accounts
	}
	effectivePlaylistURL := redactedEffectivePlaylistURL(s.Live)

	// Always redact credentials — secrets are write-only, never sent back to any client
	redactSettings(&s)

	// Build response with computed effective playlist URL
	editableSettings := filterUserEditableSettings(s.UI.UserEditableSettings)
	resp := SettingsResponseWithLive{
		SettingsResponse: SettingsResponse{
			Settings:                   s,
			DemoMode:                   h.DemoMode,
			UserEditableSettings:       editableSettings,
			UserEditableSettingsSchema: userEditableSettingsSchemaForSettings(editableSettings, s),
		},
		Live: LiveSettingsWithEffectiveURL{
			LiveSettings:         s.Live,
			EffectivePlaylistURL: effectivePlaylistURL,
		},
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func redactedEffectivePlaylistURL(live config.LiveSettings) string {
	if strings.TrimSpace(live.GetEffectivePlaylistURL()) == "" {
		return ""
	}
	return redactedPlaceholder
}

func (h *SettingsHandler) GetPublicBranding(w http.ResponseWriter, r *http.Request) {
	s, err := h.Manager.Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	branding := s.Display.Branding
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(PublicBrandingResponse{
		Branding: PublicBrandingSettings{
			HomeTVImageURL:     branding.HomeTVImageURL,
			HomeMobileLogoURL:  branding.HomeMobileLogoURL,
			SettingsTVImageURL: branding.SettingsTVImageURL,
			WebIconURL:         branding.WebIconURL,
			LoadingLogoURL:     branding.LoadingLogoURL,
		},
	})
}

func (h *SettingsHandler) GetBrandingImageStatus(w http.ResponseWriter, r *http.Request) {
	slot, ok := h.brandingSlotFromRequest(r)
	if !ok {
		jsonError(w, "Invalid branding image slot", http.StatusBadRequest)
		return
	}

	settings, err := h.Manager.Load()
	if err != nil {
		jsonError(w, "Failed to load settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	imageURL := slot.Get(settings)
	localUploaded := strings.HasPrefix(imageURL, "/branding/images/")
	resp := map[string]interface{}{
		"uploaded": localUploaded,
		"url":      imageURL,
	}
	if localUploaded {
		if path, err := h.brandingImagePath(settings, slot); err == nil {
			if info, statErr := os.Stat(path); statErr == nil {
				resp["fileSize"] = info.Size()
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *SettingsHandler) UploadBrandingImage(w http.ResponseWriter, r *http.Request) {
	slot, ok := h.brandingSlotFromRequest(r)
	if !ok {
		jsonError(w, "Invalid branding image slot", http.StatusBadRequest)
		return
	}

	if err := r.ParseMultipartForm(8 << 20); err != nil {
		jsonError(w, "File too large or invalid form", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		jsonError(w, "image file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, 8*1024*1024+1))
	if err != nil {
		jsonError(w, "Failed to read file", http.StatusInternalServerError)
		return
	}
	if len(data) == 0 {
		jsonError(w, "image file is empty", http.StatusBadRequest)
		return
	}
	if len(data) > 8*1024*1024 {
		jsonError(w, "image file too large (max 8MB)", http.StatusBadRequest)
		return
	}

	contentType := header.Header.Get("Content-Type")
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = http.DetectContentType(data)
	}

	ext := ""
	switch {
	case strings.Contains(contentType, "image/png"):
		ext = ".png"
	case strings.Contains(contentType, "image/jpeg"), strings.Contains(contentType, "image/jpg"):
		ext = ".jpg"
	default:
		jsonError(w, "invalid image format, must be PNG or JPG", http.StatusBadRequest)
		return
	}

	settings, err := h.Manager.Load()
	if err != nil {
		jsonError(w, "Failed to load settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	brandingDir := h.brandingImageDir(settings)
	if err := os.MkdirAll(brandingDir, 0o755); err != nil {
		jsonError(w, "Failed to create branding image directory", http.StatusInternalServerError)
		return
	}

	for _, oldExt := range []string{".png", ".jpg"} {
		_ = os.Remove(filepath.Join(brandingDir, slot.FileName+oldExt))
	}

	localPath := filepath.Join(brandingDir, slot.FileName+ext)
	if err := os.WriteFile(localPath, data, 0o644); err != nil {
		jsonError(w, "Failed to save branding image", http.StatusInternalServerError)
		return
	}

	imageURL := fmt.Sprintf("/branding/images/%s?v=%d", slot.FileName, time.Now().Unix())
	if err := h.Manager.Update(func(cur *config.Settings) error {
		slot.Set(cur, imageURL)
		return nil
	}); err != nil {
		_ = os.Remove(localPath)
		jsonError(w, "Failed to save settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"uploaded": true,
		"url":      imageURL,
		"fileSize": len(data),
	})
}

func (h *SettingsHandler) DeleteBrandingImage(w http.ResponseWriter, r *http.Request) {
	slot, ok := h.brandingSlotFromRequest(r)
	if !ok {
		jsonError(w, "Invalid branding image slot", http.StatusBadRequest)
		return
	}

	settings, err := h.Manager.Load()
	if err != nil {
		jsonError(w, "Failed to load settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	brandingDir := h.brandingImageDir(settings)
	for _, ext := range []string{".png", ".jpg"} {
		_ = os.Remove(filepath.Join(brandingDir, slot.FileName+ext))
	}
	if strings.HasPrefix(slot.Get(settings), "/branding/images/") {
		if err := h.Manager.Update(func(cur *config.Settings) error {
			if !strings.HasPrefix(slot.Get(*cur), "/branding/images/") {
				return config.ErrNoChange
			}
			slot.Set(cur, "")
			return nil
		}); err != nil {
			jsonError(w, "Failed to save settings: "+err.Error(), http.StatusInternalServerError)
			return
		}
		slot.Set(&settings, "")
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"uploaded": false,
		"url":      slot.Get(settings),
	})
}

func (h *SettingsHandler) ServeBrandingImage(w http.ResponseWriter, r *http.Request) {
	slot, ok := h.brandingSlotFromRequest(r)
	if !ok {
		http.Error(w, "invalid branding image slot", http.StatusBadRequest)
		return
	}

	settings, err := h.Manager.Load()
	if err != nil {
		http.Error(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	localPath, err := h.brandingImagePath(settings, slot)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Cache-Control", "public, max-age=300")
	http.ServeFile(w, r, localPath)
}
