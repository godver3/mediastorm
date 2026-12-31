package config

import (
	"strings"
	"time"
)

// GetAccountByID returns a Simkl account by its ID, or nil if not found.
func (s *SimklSettings) GetAccountByID(id string) *SimklAccount {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			return &s.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing Simkl account or adds it if not found.
func (s *SimklSettings) UpdateAccount(account SimklAccount) {
	for i := range s.Accounts {
		if s.Accounts[i].ID == account.ID {
			s.Accounts[i] = account
			return
		}
	}
	s.Accounts = append(s.Accounts, account)
}

// RemoveAccount removes a Simkl account by ID.
func (s *SimklSettings) RemoveAccount(id string) bool {
	for i := range s.Accounts {
		if s.Accounts[i].ID == id {
			s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// GetAccountByID returns a Trakt account by its ID, or nil if not found.
func (t *TraktSettings) GetAccountByID(id string) *TraktAccount {
	for i := range t.Accounts {
		if t.Accounts[i].ID == id {
			return &t.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing account or adds it if not found.
func (t *TraktSettings) UpdateAccount(account TraktAccount) {
	for i := range t.Accounts {
		if t.Accounts[i].ID == account.ID {
			t.Accounts[i] = account
			return
		}
	}
	t.Accounts = append(t.Accounts, account)
}

// RemoveAccount removes an account by ID.
func (t *TraktSettings) RemoveAccount(id string) bool {
	for i := range t.Accounts {
		if t.Accounts[i].ID == id {
			t.Accounts = append(t.Accounts[:i], t.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// PlexSettings defines Plex integration configuration.
// PlexAccount represents a registered Plex account with its auth token.
type PlexAccount struct {
	ID             string `json:"id"`                       // UUID for this account
	Name           string `json:"name"`                     // Display name
	OwnerAccountID string `json:"ownerAccountId,omitempty"` // Login account that owns this Plex account
	AuthToken      string `json:"authToken,omitempty"`      // Plex auth token
	Username       string `json:"username,omitempty"`       // Plex username
	UserID         int    `json:"userId,omitempty"`         // Plex user ID (for filtering watch history)
}

type PlexSettings struct {
	// Accounts is the list of registered Plex accounts
	Accounts []PlexAccount `json:"accounts,omitempty"`

	// Legacy fields - kept for migration
	AuthToken string `json:"authToken,omitempty"`
	Username  string `json:"username,omitempty"`
}

// GetAccountByID returns a Plex account by its ID.
func (p *PlexSettings) GetAccountByID(id string) *PlexAccount {
	for i := range p.Accounts {
		if p.Accounts[i].ID == id {
			return &p.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount updates an existing Plex account.
func (p *PlexSettings) UpdateAccount(account PlexAccount) {
	for i := range p.Accounts {
		if p.Accounts[i].ID == account.ID {
			p.Accounts[i] = account
			return
		}
	}
}

// RemoveAccount removes a Plex account by ID.
func (p *PlexSettings) RemoveAccount(id string) bool {
	for i := range p.Accounts {
		if p.Accounts[i].ID == id {
			p.Accounts = append(p.Accounts[:i], p.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// DefaultPlexBridgePort is the port Plex apps try by themselves.
const DefaultPlexBridgePort = 32400

// PlexBridgeSettings controls the optional Plex-compatible server
// (internal/plexbridge). How titles play follows the Jellyfin bridge's
// playback settings: both share one core.
type PlexBridgeSettings struct {
	Enabled    bool   `json:"enabled"`
	Host       string `json:"host,omitempty"`
	Port       int    `json:"port,omitempty"`       // default 32400
	ServerName string `json:"serverName,omitempty"` // shown in apps
	// LocalNetworks are addresses or CIDRs that need no sign-in and see
	// LocalProfileID. Both empty (the default): everyone signs in.
	LocalNetworks  []string `json:"localNetworks,omitempty"`
	LocalProfileID string   `json:"localProfileId,omitempty"`
	// Profiles maps the people of the linked Plex account to profiles:
	// Plex user ID to profile ID. Someone without an entry cannot use the
	// server, even when plex.tv shares it with them.
	Profiles map[string]string `json:"profiles,omitempty"`
	// PublishURLs are the addresses published at plex.tv, such as
	// http://192.168.1.5:32400. Empty: the host's private IPv4 addresses
	// with the port; behind Docker's bridge network that is the
	// container's, so set the host's here.
	PublishURLs []string `json:"publishUrls,omitempty"`
	// OwnAccounts lets users link their own Plex account with a profile of
	// theirs: it gets a server of its own, on the same port.
	OwnAccounts bool `json:"ownAccounts,omitempty"`
}

// JellyfinBridgeSettings controls the optional Jellyfin-compatible server that
// lets stock Jellyfin clients (web, Android TV, Swiftfin, …) browse and play
// mediastorm content. It listens on its own port; changes need a restart.
type JellyfinBridgeSettings struct {
	Enabled    bool   `json:"enabled"`
	Host       string `json:"host,omitempty"`
	Port       int    `json:"port,omitempty"`       // default 8096
	ServerName string `json:"serverName,omitempty"` // shown in client server lists
	// ServerID is the stable Jellyfin server GUID (32 hex). Generated on first start.
	ServerID string `json:"serverId,omitempty"`
	// AllowPinLogin lets a profile PIN be used as the Jellyfin password.
	AllowPinLogin bool `json:"allowPinLogin"`
	// ShowUserList lists profiles ("account/profile") to anonymous clients
	// on the sign-in screen. Off by default: the list names account logins.
	// Without it, users type the name or use Quick Connect.
	ShowUserList bool `json:"showUserList"`
	// TrustedProxies lists reverse-proxy addresses/CIDRs whose
	// X-Forwarded-For header identifies the real client (loopback is always
	// trusted). Needed for per-client login limits behind a Docker proxy.
	TrustedProxies []string `json:"trustedProxies,omitempty"`
	// BaseURL is Jellyfin's "BaseUrl": a path prefix such as "/jellyfin"
	// for a reverse proxy that serves the bridge under a subpath without
	// stripping it. The bridge answers with and without it.
	BaseURL string `json:"baseUrl,omitempty"`
	// PlaybackInfoWaitSeconds bounds how long PlaybackInfo blocks on stream resolution.
	PlaybackInfoWaitSeconds int  `json:"playbackInfoWaitSeconds,omitempty"`
	UDPDiscovery            bool `json:"udpDiscovery"`
	// QuickConnect lets a signed-in user approve another device (e.g. a TV)
	// by entering the code it shows.
	QuickConnect bool `json:"quickConnect"`
	// CopyHEVC, CopyHDR and CopyDolbyVision let stable copy sessions pass
	// HEVC/AV1, HDR10/HLG and Dolby Vision through to clients that declare
	// them, instead of transcoding to SDR H.264.
	CopyHEVC        bool `json:"copyHevc"`
	CopyHDR         bool `json:"copyHdr"`
	CopyDolbyVision bool `json:"copyDolbyVision"`
	// DisableVideoTranscoding never re-encodes video for Jellyfin clients
	// when on: it is copied whatever the client declared, and a stream that
	// cannot be copied does not play; Live TV is then passed through as
	// received. Inherit follows the server-wide setting (Transmux), off
	// transcodes for Jellyfin apps even when the server-wide setting refuses.
	DisableVideoTranscoding TranscodingSwitch `json:"disableVideoTranscoding"`
	// DisableAudioTranscoding keeps every audio track as it is, also when
	// the video is transcoded; inherit and off as for the video.
	DisableAudioTranscoding TranscodingSwitch `json:"disableAudioTranscoding"`
	// ServerVideoCopy and ServerAudioCopy are the server-wide switches
	// (Transmux), filled in when the bridge reads its settings, for the
	// switches above that inherit them.
	ServerVideoCopy bool `json:"-"`
	ServerAudioCopy bool `json:"-"`
	// AvoidVideoTranscoding makes the automatic version skip down
	// mediastorm's ranking to a release whose video the client can play
	// without transcoding, when the first choice would need it. Inherit
	// follows the server-wide setting (Transmux); it replaces the older
	// autoAvoidVideoTranscoding boolean (false reads as off).
	AvoidVideoTranscoding PreferenceSwitch `json:"avoidVideoTranscoding"`
	// ServerAvoidVideoTranscoding is the server-wide setting, filled in like
	// ServerVideoCopy.
	ServerAvoidVideoTranscoding bool `json:"-"`
	// ReleaseVersions is how many of mediastorm's top-ranked releases movies
	// and episodes offer as versions (0: no version choice, Auto only).
	ReleaseVersions int `json:"releaseVersions"`
	// WebClientDir is the jellyfin-web build served at /web (default: the
	// copy shipped in the image, /app/jellyfin-web).
	WebClientDir string `json:"webClientDir,omitempty"`
	// WebClientAutoUpdate downloads the official jellyfin-web build of the
	// supported major version into the cache, keeps it updated (daily) and
	// serves it at /web instead of WebClientDir.
	WebClientAutoUpdate bool `json:"webClientAutoUpdate,omitempty"`
}

// JellyfinAccount represents a connected Jellyfin server account.
type JellyfinAccount struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	OwnerAccountID string `json:"ownerAccountId,omitempty"`
	ServerURL      string `json:"serverUrl"`
	Token          string `json:"token,omitempty"`
	UserID         string `json:"userId,omitempty"`
	Username       string `json:"username,omitempty"`
}

// JellyfinSettings contains Jellyfin integration configuration.
type JellyfinSettings struct {
	Accounts []JellyfinAccount `json:"accounts,omitempty"`
}

// GetAccountByID returns a pointer to the Jellyfin account with the given ID, or nil.
func (j *JellyfinSettings) GetAccountByID(id string) *JellyfinAccount {
	for i := range j.Accounts {
		if j.Accounts[i].ID == id {
			return &j.Accounts[i]
		}
	}
	return nil
}

// UpdateAccount replaces the account with the matching ID.
func (j *JellyfinSettings) UpdateAccount(account JellyfinAccount) {
	for i := range j.Accounts {
		if j.Accounts[i].ID == account.ID {
			j.Accounts[i] = account
			return
		}
	}
}

// RemoveAccount removes a Jellyfin account by ID.
func (j *JellyfinSettings) RemoveAccount(id string) bool {
	for i := range j.Accounts {
		if j.Accounts[i].ID == id {
			j.Accounts = append(j.Accounts[:i], j.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// ScheduledTaskType defines the type of scheduled task
type ScheduledTaskType string

const (
	ScheduledTaskTypePlexWatchlistSync     ScheduledTaskType = "plex_watchlist_sync"
	ScheduledTaskTypeTraktListSync         ScheduledTaskType = "trakt_list_sync"
	ScheduledTaskTypeEPGRefresh            ScheduledTaskType = "epg_refresh"
	ScheduledTaskTypePlaylistRefresh       ScheduledTaskType = "playlist_refresh"
	ScheduledTaskTypeBackup                ScheduledTaskType = "backup"
	ScheduledTaskTypeLocalMediaScan        ScheduledTaskType = "local_media_scan"
	ScheduledTaskTypeTraktHistorySync      ScheduledTaskType = "trakt_history_sync"
	ScheduledTaskTypeSimklHistorySync      ScheduledTaskType = "simkl_history_sync"
	ScheduledTaskTypeSimklWatchlistSync    ScheduledTaskType = "simkl_watchlist_sync"
	ScheduledTaskTypePrewarm               ScheduledTaskType = "prewarm"
	ScheduledTaskTypePlexHistorySync       ScheduledTaskType = "plex_history_sync"
	ScheduledTaskTypeJellyfinFavoritesSync ScheduledTaskType = "jellyfin_favorites_sync"
	ScheduledTaskTypeJellyfinHistorySync   ScheduledTaskType = "jellyfin_history_sync"
	ScheduledTaskTypeMDBListWatchlistSync  ScheduledTaskType = "mdblist_watchlist_sync"
	ScheduledTaskTypeMDBListHistorySync    ScheduledTaskType = "mdblist_history_sync"
	ScheduledTaskTypeScrobHistorySync      ScheduledTaskType = "scrob_history_sync"
	ScheduledTaskTypeScrobWatchlistSync    ScheduledTaskType = "scrob_watchlist_sync"
	// ScheduledTaskTypeQualityPresetSync checks quality presets whose own
	// schedule (daily/weekly) is due for an upstream update.
	ScheduledTaskTypeQualityPresetSync ScheduledTaskType = "quality_preset_sync"
)

const ScheduledTaskLocalMediaAllLibraries = "__all__"

// BackupRetentionSettings controls how backups are automatically cleaned up
type BackupRetentionSettings struct {
	RetentionDays  int `json:"retentionDays"`  // Delete backups older than X days (0 = never auto-delete)
	RetentionCount int `json:"retentionCount"` // Keep at most X backups (0 = unlimited)
}

// ScheduledTaskFrequency defines how often a task runs
type ScheduledTaskFrequency string

const (
	ScheduledTaskFrequency1Min    ScheduledTaskFrequency = "1min"
	ScheduledTaskFrequency5Min    ScheduledTaskFrequency = "5min"
	ScheduledTaskFrequency15Min   ScheduledTaskFrequency = "15min"
	ScheduledTaskFrequency30Min   ScheduledTaskFrequency = "30min"
	ScheduledTaskFrequencyHourly  ScheduledTaskFrequency = "hourly"
	ScheduledTaskFrequency6Hours  ScheduledTaskFrequency = "6hours"
	ScheduledTaskFrequency12Hours ScheduledTaskFrequency = "12hours"
	ScheduledTaskFrequencyDaily   ScheduledTaskFrequency = "daily"
	ScheduledTaskFrequencyOnce    ScheduledTaskFrequency = "once"
)

// ScheduledTaskStatus represents the last run status
type ScheduledTaskStatus string

const (
	ScheduledTaskStatusPending ScheduledTaskStatus = "pending"
	ScheduledTaskStatusRunning ScheduledTaskStatus = "running"
	ScheduledTaskStatusSuccess ScheduledTaskStatus = "success"
	ScheduledTaskStatusError   ScheduledTaskStatus = "error"
)

// DryRunDetails contains the results of a dry run sync operation
type DryRunDetails struct {
	ToAdd    []DryRunItem `json:"toAdd,omitempty"`
	ToRemove []DryRunItem `json:"toRemove,omitempty"`
}

// DryRunItem represents a single item in dry run results
type DryRunItem struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	ID        string `json:"id"`
}

// ScheduledTask represents a single scheduled task configuration
type ScheduledTask struct {
	ID            string                 `json:"id"`
	Type          ScheduledTaskType      `json:"type"`
	Name          string                 `json:"name"`
	Enabled       bool                   `json:"enabled"`
	Frequency     ScheduledTaskFrequency `json:"frequency"`
	Config        map[string]string      `json:"config"` // Task-specific config (e.g., plexAccountId, profileId)
	LastRunAt     *time.Time             `json:"lastRunAt,omitempty"`
	LastStatus    ScheduledTaskStatus    `json:"lastStatus"`
	LastError     string                 `json:"lastError,omitempty"`
	ItemsImported int                    `json:"itemsImported,omitempty"`
	// DryRunDetails is kept out of settings.json (it can be megabytes); it lives
	// in a sidecar file, see LoadDryRunDetails. HasDryRunDetails records that
	// the last run was a dry run.
	DryRunDetails    *DryRunDetails `json:"-"`
	HasDryRunDetails bool           `json:"hasDryRunDetails,omitempty"`
	CreatedAt        time.Time      `json:"createdAt"`
}

// ScheduledTasksSettings contains all scheduled task configurations
type ScheduledTasksSettings struct {
	Tasks                []ScheduledTask `json:"tasks"`
	CheckIntervalSeconds int             `json:"checkIntervalSeconds"` // How often scheduler checks for due tasks (default: 60)
}

// NetworkSettings configures network-aware backend URL switching.
// When the device is connected to the home WiFi network (matching HomeWifiSSID),
// the frontend will use HomeBackendUrl. Otherwise, it uses RemoteBackendUrl.
// This allows seamless switching between local and remote access.
type NetworkSettings struct {
	HomeWifiSSID     string `json:"homeWifiSSID"`     // WiFi SSID to detect for home network (e.g., "MyHomeWiFi")
	HomeBackendUrl   string `json:"homeBackendUrl"`   // Backend URL when on home WiFi (e.g., "http://192.168.1.100:7777/api")
	RemoteBackendUrl string `json:"remoteBackendUrl"` // Backend URL when on mobile/other networks (e.g., "https://myserver.com:7777/api")
}

// QualityPresetSimple selects the simple filtering and ranking settings
// instead of a quality preset.
const QualityPresetSimple = "simple"

// QualityPresetLocal plays the profile's copy of a title from a local library
// instead of searching: the "Library copy" choice, offered (and the default)
// only for titles a local library has.
const QualityPresetLocal = "local"

// QualityPresetSource is a TRaSH-format snapshot source.
type QualityPresetSource struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // github, url, bundled
	Repo     string `json:"repo,omitempty"`
	Ref      string `json:"ref,omitempty"`
	URL      string `json:"url,omitempty"`
	Priority int    `json:"priority"`
	Enabled  bool   `json:"enabled"`
}

// QualityPresetsSettings controls quality presets.
type QualityPresetsSettings struct {
	// Disabled switches quality presets off server-wide: every search uses
	// the simple ranking, apps offer no picker and presets are not synced.
	// The presets and all selections are kept for when it is switched on.
	Disabled bool `json:"disabled,omitempty"`
	// MoviePreset and SeriesPreset are preset IDs; "" or "simple" use the
	// simple filtering and ranking settings.
	MoviePreset  string `json:"moviePreset,omitempty"`
	SeriesPreset string `json:"seriesPreset,omitempty"`
	// AnimeMoviePreset and AnimeSeriesPreset rank anime titles; "" falls
	// back to MoviePreset and SeriesPreset.
	AnimeMoviePreset  string `json:"animeMoviePreset,omitempty"`
	AnimeSeriesPreset string `json:"animeSeriesPreset,omitempty"`
	// AnimeOnlyInPickers hides presets meant for every title (and the
	// simple ranking) from version pickers on anime titles, leaving the
	// anime presets.
	AnimeOnlyInPickers bool `json:"animeOnlyInPickers,omitempty"`
	// AllowRequestOverride lets clients pick another preset per search,
	// for example while choosing the stream for an episode.
	AllowRequestOverride bool `json:"allowRequestOverride"`
	// PickerPresets are the choices offered in version pickers (the web
	// player's release list and the version menu of Jellyfin clients), in
	// order: preset IDs and QualityPresetSimple. Searches may always use
	// them, even when AllowRequestOverride is off.
	PickerPresets []string `json:"pickerPresets,omitempty"`
	// HiddenByDefault are offered presets that profiles' version pickers
	// leave out unless a profile shows them itself.
	HiddenByDefault []string `json:"hiddenByDefault,omitempty"`
	// IgnoreLibraryCopies: playing a catalog title always searches. By
	// default a title one of the profile's local libraries has plays from
	// there (QualityPresetLocal), unless another preset is picked for it.
	IgnoreLibraryCopies bool `json:"ignoreLibraryCopies,omitempty"`
	// Sources are the TRaSH-format snapshot sources, merged by priority
	// (lower first). Empty means TRaSH-Guides on GitHub.
	Sources []QualityPresetSource `json:"sources,omitempty"`
}

// OffersInPicker reports whether id (a preset ID or QualityPresetSimple) is
// offered in version pickers.
func (q QualityPresetsSettings) OffersInPicker(id string) bool {
	if q.Disabled {
		return false
	}
	id = strings.TrimSpace(id)
	for _, offered := range q.PickerPresets {
		if strings.EqualFold(offered, id) {
			return id != ""
		}
	}
	return false
}

// AllowsRequestPreset reports whether a single search may ask for id
// instead of the preset its profile and device would use.
func (q QualityPresetsSettings) AllowsRequestPreset(id string) bool {
	return !q.Disabled && strings.TrimSpace(id) != "" && (q.AllowRequestOverride || q.OffersInPicker(id))
}

// RankingCriterionID identifies a ranking criterion.
type RankingCriterionID string

const (
	RankingServicePriority   RankingCriterionID = "service-priority"
	RankingPreferredTerms    RankingCriterionID = "preferred-terms"
	RankingNonPreferredTerms RankingCriterionID = "non-preferred-terms"
	RankingResolution        RankingCriterionID = "resolution"
	RankingLanguage          RankingCriterionID = "language"
	RankingSize              RankingCriterionID = "size"
	RankingPreferredScraper  RankingCriterionID = "preferred-scraper"
)

// RankingCriterion represents a single ranking criterion with its configuration.
type RankingCriterion struct {
	ID      RankingCriterionID `json:"id"`
	Name    string             `json:"name"`
	Enabled bool               `json:"enabled"`
	Order   int                `json:"order"`
}

// RankingSettings holds the ordered list of ranking criteria.
type RankingSettings struct {
	Criteria           []RankingCriterion `json:"criteria"`
	NewestReleaseFirst bool               `json:"newestReleaseFirst,omitempty"`
	PreferSameRelease  bool               `json:"preferSameRelease,omitempty"` // series prequeue keeps the last release group
	SplitByService     bool               `json:"splitByService,omitempty"`
	Debrid             *RankingSettings   `json:"debrid,omitempty"`
	Usenet             *RankingSettings   `json:"usenet,omitempty"`
}
