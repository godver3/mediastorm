package config

import (
	"strings"
)

// MigrateLibraryShelfConfigs converts the legacy local-library shelf shape,
// whose shelf ID doubled as its source reference, into an explicit libraryId.
func MigrateLibraryShelfConfigs(shelves []ShelfConfig) bool {
	changed := false
	for i := range shelves {
		if shelves[i].Type != "local-library" && shelves[i].Type != "library" {
			continue
		}
		if shelves[i].LibraryID == "" && strings.HasPrefix(shelves[i].ID, "local-library-") {
			shelves[i].LibraryID = strings.TrimPrefix(shelves[i].ID, "local-library-")
			changed = true
		}
		if shelves[i].Type == "local-library" {
			shelves[i].Type = "library"
			changed = true
		}
	}
	return changed
}

// HDRDVPolicy determines what HDR/DV content to exclude from search results.
type HDRDVPolicy string

const (
	// HDRDVPolicyNoExclusion excludes all HDR/DV content - only SDR allowed
	HDRDVPolicyNoExclusion HDRDVPolicy = "none"
	// HDRDVPolicyIncludeHDR allows HDR and DV profile 7/8 (DV profile 5 rejected at probe time)
	HDRDVPolicyIncludeHDR HDRDVPolicy = "hdr"
	// HDRDVPolicyIncludeHDRDV allows all content including all DV profiles - no filtering
	HDRDVPolicyIncludeHDRDV HDRDVPolicy = "hdr_dv"
)

// UnknownTrackPolicy controls whether automatic resolution should prefer files
// whose probed audio/subtitle tracks have language metadata.
type UnknownTrackPolicy string

const (
	UnknownTrackPolicyNone      UnknownTrackPolicy = "none"
	UnknownTrackPolicyAudio     UnknownTrackPolicy = "audio"
	UnknownTrackPolicySubtitles UnknownTrackPolicy = "subtitles"
	UnknownTrackPolicyBoth      UnknownTrackPolicy = "both"
)

func isValidUnknownTrackPolicy(policy UnknownTrackPolicy) bool {
	switch policy {
	case UnknownTrackPolicyNone, UnknownTrackPolicyAudio, UnknownTrackPolicySubtitles, UnknownTrackPolicyBoth:
		return true
	default:
		return false
	}
}

// FilterSettings controls content filtering preferences.
type FilterSettings struct {
	MaxSizeMovieGB         float64                  `json:"maxSizeMovieGb"`
	MaxSizeEpisodeGB       float64                  `json:"maxSizeEpisodeGb"`
	MaxResolution          string                   `json:"maxResolution"`                    // Maximum resolution (e.g., "720p", "1080p", "2160p", empty = no limit)
	HDRDVPolicy            HDRDVPolicy              `json:"hdrDvPolicy"`                      // HDR/DV inclusion policy: "none" (no exclusion), "hdr" (include HDR + DV 7/8), "hdr_dv" (include all HDR/DV)
	RequiredTerms          []string                 `json:"requiredTerms,omitempty"`          // Terms where at least one must match for a result to be kept
	FilterOutTerms         []string                 `json:"filterOutTerms"`                   // Terms to filter out from results (case-insensitive match in title)
	PreferredTerms         []string                 `json:"preferredTerms"`                   // Terms to prioritize in results (case-insensitive match in title)
	NonPreferredTerms      []string                 `json:"nonPreferredTerms"`                // Terms to derank in results (case-insensitive match in title, ranked lower but not removed)
	DownloadPreferredTerms []string                 `json:"downloadPreferredTerms,omitempty"` // Terms to strongly prioritize only for download/prequeue selection
	PreferredScraper       string                   `json:"preferredScraper,omitempty"`       // Name of the preferred torrent scraper (empty = none)
	ServicePriority        StreamingServicePriority `json:"servicePriority"`                  // Priority for service type in search results
	UnknownTrackPolicy     UnknownTrackPolicy       `json:"unknownTrackPolicy,omitempty"`     // Post-probe automatic selection preference for files with known audio/subtitle language metadata
	// AdaptivePlaybackEnabled lets each client auto-cap stream size (from its measured
	// connection speed) and HDR/DV policy (from its display capability). Clients report
	// the measurements; the caps are applied transiently at search time.
	AdaptivePlaybackEnabled bool `json:"adaptivePlaybackEnabled,omitempty"`
	// AdaptiveTargetBufferFactor is the fraction of measured throughput a file's average
	// bitrate may consume and still be considered comfortably streamable (0-1, default 0.7).
	AdaptiveTargetBufferFactor float64 `json:"adaptiveTargetBufferFactor,omitempty"`
	// RealDebridRestrictedTermsFilterEnabled skips Real-Debrid resolution for
	// release titles matching the known restricted-file pattern. The candidate
	// remains eligible for other debrid providers and Usenet.
	RealDebridRestrictedTermsFilterEnabled bool `json:"realDebridRestrictedTermsFilterEnabled"`
	// SplitByService enables Debrid/Usenet overrides for ranking/filtering fields.
	SplitByService bool            `json:"splitByService,omitempty"`
	Debrid         *FilterSettings `json:"debrid,omitempty"`
	Usenet         *FilterSettings `json:"usenet,omitempty"`
}

// AnimeFilteringSettings controls anime-specific language preferences.
type AnimeFilteringSettings struct {
	AnimeLanguageEnabled   bool   `json:"animeLanguageEnabled"`   // When enabled, boost preferred language and derank others for anime content
	AnimePreferredLanguage string `json:"animePreferredLanguage"` // ISO 639-2/B code for preferred anime language (e.g. "eng")
}

// UISettings captures user interface preferences shared with the clients.
type UISettings struct {
	LoadingAnimationEnabled                   bool `json:"loadingAnimationEnabled"`
	NavigationTabVisibilityIncludesSystemTabs bool `json:"navigationTabVisibilityIncludesSystemTabs,omitempty"`
	NavigationTabVisibilityIncludesWatchlist  bool `json:"navigationTabVisibilityIncludesWatchlist,omitempty"`
	NavigationTabVisibilityIncludesSports     bool `json:"navigationTabVisibilityIncludesSports,omitempty"`
	// UserEditableSettings is the server-owner allowlist of global setting paths
	// that may be presented in authenticated client settings screens.
	UserEditableSettings        []string `json:"userEditableSettings,omitempty"`
	OnboardingCompleted         bool     `json:"onboardingCompleted,omitempty"`
	OnboardingSkipped           bool     `json:"onboardingSkipped,omitempty"`
	OnboardingCompletedAt       string   `json:"onboardingCompletedAt,omitempty"`
	OnboardingSkippedAt         string   `json:"onboardingSkippedAt,omitempty"`
	AdminWalkthroughDismissed   bool     `json:"adminWalkthroughDismissed,omitempty"`
	AdminWalkthroughDismissedAt string   `json:"adminWalkthroughDismissedAt,omitempty"`
}

// DisplaySettings controls UI display preferences.
type DisplaySettings struct {
	// BadgeVisibility controls which badges appear on media cards.
	// Valid values: "watchProgress", "releaseStatus", "watchState", "unwatchedCount"
	BadgeVisibility []string `json:"badgeVisibility"`
	// NavigationTabVisibility controls which app navigation tabs are shown.
	// Valid values: "home", "watchlist", "search", "lists", "live", "sports", "profiles", "downloads", "settings", "admin"
	NavigationTabVisibility []string `json:"navigationTabVisibility,omitempty"`
	// WatchStateIconStyle controls the color of watch state icons.
	// "colored" (default) = green/yellow circles, "white" = all white circles
	WatchStateIconStyle string `json:"watchStateIconStyle"`
	// HideWatched filters out fully watched content from trending shelves and custom lists.
	HideWatched bool `json:"hideWatched,omitempty"`
	// IncludeUnreleasedMoviesInLists keeps unreleased/upcoming movies in list-style shelves and list APIs.
	IncludeUnreleasedMoviesInLists bool `json:"includeUnreleasedMoviesInLists"`
	// IncludeUnreleasedShowsInLists keeps unreleased/upcoming shows in list-style shelves and list APIs.
	IncludeUnreleasedShowsInLists bool `json:"includeUnreleasedShowsInLists"`
	// IncludeUnreleasedMoviesInSearch keeps unreleased/upcoming movies in metadata search results.
	IncludeUnreleasedMoviesInSearch bool `json:"includeUnreleasedMoviesInSearch"`
	// IncludeUnreleasedShowsInSearch keeps unreleased/upcoming shows in metadata search results.
	IncludeUnreleasedShowsInSearch bool `json:"includeUnreleasedShowsInSearch"`
	// AlwaysShowProfileSelector forces the profile picker on every app open / un-background.
	AlwaysShowProfileSelector bool `json:"alwaysShowProfileSelector"`
	// BypassFilteringForAIOStreamsOnly skips mediastorm filtering/ranking when AIOStreams is the only active search source.
	BypassFilteringForAIOStreamsOnly bool `json:"bypassFilteringForAioStreamsOnly"`
	// ShowParsedBadges shows parsed metadata badges instead of raw titles in manual selection.
	ShowParsedBadges bool `json:"showParsedBadges,omitempty"`
	// ShowStreamSourceInfo displays stream service and debrid provider information in selection and playback UI.
	ShowStreamSourceInfo bool `json:"showStreamSourceInfo"`
	// CleanPosters hides text overlays and gradient backgrounds on poster cards.
	CleanPosters bool `json:"cleanPosters,omitempty"`
	// DisableMobileTopCarousel hides the top hero carousel on mobile home.
	DisableMobileTopCarousel bool `json:"disableMobileTopCarousel,omitempty"`
	// HideContinueWatchingHeroMetadata hides year and overview text from the TV home hero for Continue Watching.
	HideContinueWatchingHeroMetadata bool `json:"hideContinueWatchingHeroMetadata,omitempty"`
	// MoveDetailsRatingsToMetadata moves TV Details ratings from beneath the poster to the title metadata area.
	MoveDetailsRatingsToMetadata bool `json:"moveDetailsRatingsToMetadata,omitempty"`
	// HideDetailsPoster hides the poster on the TV Details page.
	HideDetailsPoster bool `json:"hideDetailsPoster,omitempty"`
	// ShowDetailsPrequeueFilename shows the prequeued release filename beneath the native TV Details button row.
	ShowDetailsPrequeueFilename bool `json:"showDetailsPrequeueFilename,omitempty"`
	// ShowDetailsSelectedTracks shows the audio and subtitle tracks playback will use beneath the native TV Details button row.
	ShowDetailsSelectedTracks bool `json:"showDetailsSelectedTracks,omitempty"`
	// HideTVDrawerRail fully hides the collapsed TV navigation drawer instead of leaving its icon rail visible.
	HideTVDrawerRail bool `json:"hideTvDrawerRail,omitempty"`
	// SimpleMode reduces the frontend to essential browsing and playback choices.
	SimpleMode bool `json:"simpleMode,omitempty"`
	// SimpleModeHomeShelves is the ordered list of configured home shelf IDs shown in M.O.M. Mode™.
	SimpleModeHomeShelves []string `json:"simpleModeHomeShelves,omitempty"`
	// DisableTVHomeCardDimming keeps trailing home shelf cards fully visible on TV platforms.
	DisableTVHomeCardDimming bool `json:"disableTvHomeCardDimming,omitempty"`
	// EnableAnimations controls application UI motion such as animated scrolling and transitions.
	EnableAnimations bool `json:"enableAnimations"`
	// EnableHeroArtPanning animates TV hero artwork with a slow pan/zoom effect.
	EnableHeroArtPanning bool `json:"enableHeroArtPanning"`
	// EnableHeroArtRotation cycles through alternate TV hero artwork.
	EnableHeroArtRotation bool `json:"enableHeroArtRotation"`
	// ShowSeriesBackdropForMissingEpisodeArt uses show landscape art when an episode thumbnail is unavailable.
	ShowSeriesBackdropForMissingEpisodeArt bool `json:"showSeriesBackdropForMissingEpisodeArt,omitempty"`
	// BlurUnwatchedEpisodeThumbnails blurs Details-page thumbnails for unwatched episodes.
	BlurUnwatchedEpisodeThumbnails bool `json:"blurUnwatchedEpisodeThumbnails,omitempty"`
	// BlurUnwatchedEpisodeThumbnailsIncludeCurrent applies thumbnail blurring to the selected/current episode too.
	BlurUnwatchedEpisodeThumbnailsIncludeCurrent bool `json:"blurUnwatchedEpisodeThumbnailsIncludeCurrent,omitempty"`
	// BlurUnwatchedEpisodeOverviews blurs Details-page overview text for unwatched episodes.
	BlurUnwatchedEpisodeOverviews bool `json:"blurUnwatchedEpisodeOverviews,omitempty"`
	// BlurUnwatchedEpisodeOverviewsIncludeCurrent applies overview blurring to the selected/current episode too.
	BlurUnwatchedEpisodeOverviewsIncludeCurrent bool `json:"blurUnwatchedEpisodeOverviewsIncludeCurrent,omitempty"`
	// AppLanguage overrides the app UI language (ISO 639-1 code, e.g. "en", "fr"). Empty = use device locale.
	AppLanguage string `json:"appLanguage,omitempty"`
	// Appearance controls app-wide visual accessibility and theming preferences.
	Appearance AppearanceSettings `json:"appearance,omitempty"`
	// Branding controls runtime-customizable app branding images.
	Branding BrandingSettings `json:"branding,omitempty"`
}

// BrandingSettings controls runtime-customizable app branding images.
type BrandingSettings struct {
	HomeTVImageURL     string `json:"homeTvImageUrl,omitempty"`     // Recommended 2330x1000 or equivalent 2.33:1 TV-safe crop
	HomeMobileLogoURL  string `json:"homeMobileLogoUrl,omitempty"`  // Recommended 1280x768 to match the bundled mobile branding image
	SettingsTVImageURL string `json:"settingsTvImageUrl,omitempty"` // Recommended 1200x1200 square image
	WebIconURL         string `json:"webIconUrl,omitempty"`         // Recommended 256x256 square icon for web UI favicon/nav
	LoadingLogoURL     string `json:"loadingLogoUrl,omitempty"`     // Recommended 800x320 transparent PNG or wide logo
	// WizardSourceURL holds the original uncropped image uploaded via the
	// branding wizard so it can be reloaded and re-cropped later without
	// re-selecting the file. Not a user-facing branding surface.
	WizardSourceURL string `json:"wizardSourceUrl,omitempty"`
}

// AppearanceSettings controls app-wide visual accessibility and theming preferences.
type AppearanceSettings struct {
	FontScale            *float64 `json:"fontScale,omitempty"`            // App text scale multiplier (1.0 = default)
	AccentColor          string   `json:"accentColor,omitempty"`          // Primary accent color as #RRGGBB
	TextColor            string   `json:"textColor,omitempty"`            // Primary text color as #RRGGBB
	SecondaryTextColor   string   `json:"secondaryTextColor,omitempty"`   // Secondary text color as #RRGGBB
	BackgroundColor      string   `json:"backgroundColor,omitempty"`      // Page background color as #RRGGBB
	ModalBackgroundColor string   `json:"modalBackgroundColor,omitempty"` // Modal background color as #RRGGBB
	ButtonStyle          string   `json:"buttonStyle,omitempty"`          // "soft", "outlined", or "filled"
	ButtonRadius         string   `json:"buttonRadius,omitempty"`         // "square", "rounded", or "pill"
	HighContrast         *bool    `json:"highContrast,omitempty"`         // Strengthen text/borders/background contrast
	ReduceOverlays       *bool    `json:"reduceOverlays,omitempty"`       // Prefer flatter, less translucent surfaces
}

// SubtitleSettings defines subtitle provider configuration.
type SubtitleSettings struct {
	OpenSubtitlesUsername string `json:"openSubtitlesUsername"`
	OpenSubtitlesPassword string `json:"openSubtitlesPassword"`
	SubDLAPIKey           string `json:"subdlApiKey,omitempty"`
	SubSourceAPIKey       string `json:"subsourceApiKey,omitempty"`
	EnableTranslatedSubs  bool   `json:"enableTranslatedSubs"`
}

// MDBListAccount represents a registered MDBList account with its API key.
type MDBListAccount struct {
	ID             string `json:"id"`                       // UUID for this account
	Name           string `json:"name"`                     // Display name
	APIKey         string `json:"apiKey"`                   // MDBList API key
	OwnerAccountID string `json:"ownerAccountId,omitempty"` // Login account that owns this integration
}

// PublicMetaDBAccount keeps API credentials on the server, outside shelf data.
type PublicMetaDBAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	APIKey         string `json:"apiKey"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
}

type PublicMetaDBSettings struct {
	Accounts []PublicMetaDBAccount `json:"accounts,omitempty"`
}

func (s PublicMetaDBSettings) GetAccountByID(id string) *PublicMetaDBAccount {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			return &s.Accounts[i]
		}
	}
	return nil
}

// MDBListSettings defines MDBList integration for aggregated ratings and scrobbling.
type MDBListSettings struct {
	APIKey         string           `json:"apiKey"` // Legacy global API key (used for ratings when no accounts configured)
	Enabled        bool             `json:"enabled"`
	EnabledRatings []string         `json:"enabledRatings"`     // Which rating sources to display: trakt, imdb, tmdb, letterboxd, tomatoes, audience, metacritic
	Accounts       []MDBListAccount `json:"accounts,omitempty"` // Registered MDBList accounts
}

// GetAccountByID returns an MDBList account by its ID, or nil if not found.
func (m *MDBListSettings) GetAccountByID(id string) *MDBListAccount {
	for i := range m.Accounts {
		if m.Accounts[i].ID == id {
			return &m.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing MDBList account or adds it if not found.
func (m *MDBListSettings) UpdateAccount(account MDBListAccount) {
	for i := range m.Accounts {
		if m.Accounts[i].ID == account.ID {
			m.Accounts[i] = account
			return
		}
	}
	m.Accounts = append(m.Accounts, account)
}

// RemoveAccount removes an MDBList account by ID.
func (m *MDBListSettings) RemoveAccount(id string) bool {
	for i := range m.Accounts {
		if m.Accounts[i].ID == id {
			m.Accounts = append(m.Accounts[:i], m.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// TraktAccount represents a registered Trakt account with its own credentials and OAuth tokens.
type TraktAccount struct {
	ID                string `json:"id"`                          // UUID for this account
	Name              string `json:"name"`                        // Display name (defaults to Trakt username)
	OwnerAccountID    string `json:"ownerAccountId,omitempty"`    // Login account that owns this Trakt account (empty = master/shared)
	ClientID          string `json:"clientId"`                    // Trakt API client ID
	ClientSecret      string `json:"clientSecret"`                // Trakt API client secret
	AccessToken       string `json:"accessToken,omitempty"`       // OAuth access token
	RefreshToken      string `json:"refreshToken,omitempty"`      // OAuth refresh token
	ExpiresAt         int64  `json:"expiresAt,omitempty"`         // Unix timestamp when access token expires
	Username          string `json:"username,omitempty"`          // Trakt username (populated after OAuth)
	ScrobblingEnabled bool   `json:"scrobblingEnabled,omitempty"` // Whether to scrobble for profiles using this account
}

// TraktSettings defines Trakt integration configuration.
type TraktSettings struct {
	// Accounts is the list of registered Trakt accounts
	Accounts []TraktAccount `json:"accounts,omitempty"`

	// Legacy fields - kept for migration, will be moved to Accounts on load
	ClientID          string `json:"clientId,omitempty"`
	ClientSecret      string `json:"clientSecret,omitempty"`
	AccessToken       string `json:"accessToken,omitempty"`
	RefreshToken      string `json:"refreshToken,omitempty"`
	ExpiresAt         int64  `json:"expiresAt,omitempty"`
	Username          string `json:"username,omitempty"`
	ScrobblingEnabled bool   `json:"scrobblingEnabled,omitempty"`
}

// SimklAccount represents a registered Simkl account with app credentials and a user token.
type SimklAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
	ClientID       string `json:"clientId"`
	ClientSecret   string `json:"clientSecret,omitempty"`
	AccessToken    string `json:"accessToken,omitempty"`
	Username       string `json:"username,omitempty"`
	// AUTH V2 apps (Simkl's default for new apps) get 7-day access tokens
	// renewed with a refresh token. V1 (PIN) tokens leave these empty.
	AuthVersion  string `json:"authVersion,omitempty"` // "v2" for AUTH V2 grants
	RefreshToken string `json:"refreshToken,omitempty"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"` // access token expiry, unix seconds
}

// SimklSettings defines Simkl integration configuration.
type SimklSettings struct {
	Accounts []SimklAccount `json:"accounts,omitempty"`
}

// ScrobAccount represents a user on a self-hosted Scrob instance. The API key
// is sufficient for inbound history reads. Username/password are optional and
// are used to obtain Scrob's short-lived bearer token for outbound writes.
type ScrobAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
	BaseURL        string `json:"baseUrl"`
	APIKey         string `json:"apiKey"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	TOTPSecret     string `json:"totpSecret,omitempty"`
}

// ScrobSettings defines self-hosted Scrob integrations.
type ScrobSettings struct {
	Accounts []ScrobAccount `json:"accounts,omitempty"`
}

func (s *ScrobSettings) GetAccountByID(id string) *ScrobAccount {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			return &s.Accounts[i]
		}
	}
	return nil
}

func (s *ScrobSettings) RemoveAccount(id string) bool {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
			return true
		}
	}
	return false
}
