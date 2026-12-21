package handlers

import (
	"context"
	"html/template"

	"novastream/config"
	"novastream/internal/importer"
	"novastream/internal/parentauth"
	internalpool "novastream/internal/pool"

	"novastream/models"
	"novastream/services/accounts"
	"novastream/services/calendar"
	"novastream/services/debrid"
	"novastream/services/history"
	"novastream/services/invitations"
	"novastream/services/libraryaccess"
	"novastream/services/localmedia"
	"novastream/services/metadata"
	"novastream/services/notifications"
	"novastream/services/plex"
	"novastream/services/remoteaccess"
	"novastream/services/remotemedia"
	"novastream/services/sessions"
	"novastream/services/trakt"
	user_settings "novastream/services/user_settings"
	"novastream/services/users"
	"novastream/services/watchlist"
)

// AdminUIHandler serves the admin dashboard UI
type AdminUIHandler struct {
	GuideChanged          func()
	profileCopies         ProfileCopyServices
	usenetSpeed           usenetSpeedSampler
	settingsTemplate      *template.Template
	sportsTemplate        *template.Template
	presetsTemplate       *template.Template
	sportsHandler         *SportsHandler
	statusTemplate        *template.Template
	historyTemplate       *template.Template
	toolsTemplate         *template.Template
	hiddenItemsTemplate   *template.Template
	resolvedNZBTemplate   *template.Template
	badStreamsTemplate    *template.Template
	shareLinksTemplate    *template.Template
	searchTemplate        *template.Template
	playbackTemplate      *template.Template
	loginTemplate         *template.Template
	registerTemplate      *template.Template
	accountsTemplate      *template.Template
	pairedDevicesTemplate *template.Template
	jfDevicesTemplate     *template.Template
	libraryTemplate       *template.Template
	kidsSettingsTemplate  *template.Template
	backupTemplate        *template.Template
	calendarTemplate      *template.Template
	performanceTemplate   *template.Template
	logsTemplate          *template.Template
	connectionsTemplate   *template.Template
	prequeueTemplate      *template.Template
	recordingsTemplate    *template.Template
	liveLineupTemplate    *template.Template
	onboardingTemplate    *template.Template
	notificationsTemplate *template.Template
	settingsPath          string
	logFile               string
	hlsManager            *HLSManager
	usersService          *users.Service
	userSettingsService   *user_settings.Service
	usenetPoolManager     internalpool.Manager
	historyService        *history.Service
	watchlistService      *watchlist.Service
	hiddenItemsService    hiddenItemsService
	accountsService       *accounts.Service
	parentAuthorization   *parentauth.Guard
	invitationsService    *invitations.Service
	remoteAccessService   *remoteaccess.Service
	sessionsService       *sessions.Service
	plexClient            *plex.Client
	traktClient           *trakt.Client
	configManager         *config.Manager
	metadataService       MetadataService
	debridSearchService   *debrid.SearchService
	localMediaService     *localmedia.Service
	remoteMediaService    *remotemedia.Service
	libraryAccessService  *libraryaccess.Service
	calendarService       *calendar.Service
	clientsService        clientsService
	clientSettingsService clientSettingsService
	logsHandler           *LogsHandler
	resolvedNZBService    resolvedNZBService
	notificationService   *notifications.Service
	databaseMaintenance   databaseMaintenanceService
	serverBasePath        string // server-level base path from config (e.g. "/mediastorm")
}

type databaseMaintenanceService interface {
	ClearWatchHistory() (int, error)
	ClearPlaybackProgress() (int, error)
	ClearWatchlists() (int, error)
}

type adminDatabaseMaintenance struct {
	history   *history.Service
	watchlist *watchlist.Service
}

func (m adminDatabaseMaintenance) ClearWatchHistory() (int, error) {
	return m.history.ClearWatchHistory()
}

func (m adminDatabaseMaintenance) ClearPlaybackProgress() (int, error) {
	return m.history.ClearPlaybackProgress()
}

func (m adminDatabaseMaintenance) ClearWatchlists() (int, error) {
	return m.watchlist.Clear()
}

type resolvedNZBService interface {
	ListResolvedNZBs(ctx context.Context, filter string, page, perPage int) (*importer.ResolvedNZBListResult, error)
	DeleteResolvedNZB(ctx context.Context, key string) error
}

// MetadataService interface for metadata operations
type MetadataService interface {
	ClearCache() error
	MovieDetails(ctx context.Context, req models.MovieDetailsQuery) (*models.Title, error)
	SeriesDetails(ctx context.Context, req models.SeriesDetailsQuery) (*models.SeriesDetails, error)
	SeriesInfo(ctx context.Context, req models.SeriesDetailsQuery) (*models.Title, error)
	GetCacheManagerStatus() metadata.CacheManagerStatus
	RefreshTrendingCache()
	GetTopTenWorkerStatus() metadata.TopTenWorkerStatus
	TriggerTopTenRefresh()
}

// SetMetadataService sets the metadata service for cache clearing and overview fetching
func (h *AdminUIHandler) SetMetadataService(ms MetadataService) {
	h.metadataService = ms
}

// SetDebridSearchService sets the debrid search service for scraper hot reloads.
func (h *AdminUIHandler) SetDebridSearchService(ds *debrid.SearchService) {
	h.debridSearchService = ds
}

// SetUsenetPoolManager sets the live NNTP pool used for dashboard diagnostics.
func (h *AdminUIHandler) SetUsenetPoolManager(pm internalpool.Manager) {
	h.usenetPoolManager = pm
}

// SetHistoryService sets the history service for watch history data
func (h *AdminUIHandler) SetHistoryService(hs *history.Service) {
	h.historyService = hs
}

// SetWatchlistService sets the watchlist service for importing items
func (h *AdminUIHandler) SetWatchlistService(ws *watchlist.Service) {
	h.watchlistService = ws
}

// SetDatabaseMaintenanceServices enables master-only destructive database
// maintenance actions while keeping service caches consistent.
func (h *AdminUIHandler) SetDatabaseMaintenanceServices(hs *history.Service, ws *watchlist.Service) {
	h.databaseMaintenance = adminDatabaseMaintenance{history: hs, watchlist: ws}
}

func (h *AdminUIHandler) SetHiddenItemsService(svc hiddenItemsService) {
	h.hiddenItemsService = svc
}

// SetLocalMediaService sets the local media service for library management.
func (h *AdminUIHandler) SetLocalMediaService(ls *localmedia.Service) {
	h.localMediaService = ls
}

func (h *AdminUIHandler) SetRemoteMediaService(service *remotemedia.Service) {
	h.remoteMediaService = service
}

func (h *AdminUIHandler) SetLibraryAccessService(service *libraryaccess.Service) {
	h.libraryAccessService = service
}

// SetAccountsService sets the accounts service for account management
func (h *AdminUIHandler) SetAccountsService(as *accounts.Service) {
	h.accountsService = as
	if as != nil {
		h.parentAuthorization = parentauth.New(as)
	} else {
		h.parentAuthorization = nil
	}
}

// SetInvitationsService sets the invitations service for invitation link management
func (h *AdminUIHandler) SetInvitationsService(is *invitations.Service) {
	h.invitationsService = is
}

// SetRemoteAccessService sets the service used for paired app connection invites.
func (h *AdminUIHandler) SetRemoteAccessService(rs *remoteaccess.Service) {
	h.remoteAccessService = rs
}

// SetSessionsService sets the sessions service for session management
func (h *AdminUIHandler) SetSessionsService(ss *sessions.Service) {
	h.sessionsService = ss
}

// SetClientsService sets the clients service for propagation
func (h *AdminUIHandler) SetClientsService(cs clientsService) {
	h.clientsService = cs
}

// SetClientSettingsService sets the client settings service for propagation
func (h *AdminUIHandler) SetClientSettingsService(css clientSettingsService) {
	h.clientSettingsService = css
}

func (h *AdminUIHandler) SetLogsHandler(lh *LogsHandler) {
	h.logsHandler = lh
}

func (h *AdminUIHandler) SetResolvedNZBService(svc resolvedNZBService) {
	h.resolvedNZBService = svc
}

// SetCalendarService sets the calendar service for the calendar admin page
func (h *AdminUIHandler) SetCalendarService(cs *calendar.Service) {
	h.calendarService = cs
}

func (h *AdminUIHandler) SetNotificationService(service *notifications.Service) {
	h.notificationService = service
}
