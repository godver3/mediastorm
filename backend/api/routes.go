package api

import (
	"net/http"
	"strconv"

	"novastream/handlers"
	"novastream/internal/requestsecurity"
	"novastream/services/accounts"
	"novastream/services/profileunlock"
	"novastream/services/sessions"
	"novastream/services/users"
	"novastream/utils"

	"github.com/gorilla/mux"
)

func itoa(i int) string      { return strconv.Itoa(i) }
func itoa64(i uint64) string { return strconv.FormatUint(i, 10) }

// localhostOnlyMiddleware restricts access using the actual TCP peer. The Host
// header is attacker-controlled and must never be used as an authorization
// boundary.
func localhostOnlyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requestsecurity.IsLoopback(r) {
			http.Error(w, "Debug endpoints only accessible from localhost", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// directLoopbackOnlyMiddleware is localhostOnlyMiddleware plus a rejection of
// requests that carry proxy-forwarding headers. A same-host reverse proxy makes
// every request arrive from a loopback peer; legitimate local callers (the
// built-in transcoder) connect directly and never set these headers.
func directLoopbackOnlyMiddleware(next http.Handler) http.Handler {
	return localhostOnlyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The iroh host relays remote peers from 127.0.0.1 and marks them with
		// X-Mediastorm-Iroh-Proxy, so those are not local callers either.
		for _, h := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "X-Mediastorm-Iroh-Proxy"} {
			if r.Header.Get(h) != "" {
				http.Error(w, "Debug endpoints only accessible from localhost", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
}

const maxAPIRequestBodyBytes int64 = 32 << 20

func apiSecurityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if requestsecurity.IsSecure(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxAPIRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// corsMiddleware handles CORS for API routes, reflecting origin only for local/private sources
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && utils.IsAllowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, X-PIN, X-Client-ID, X-Profile-Unlock, X-Account-Password, X-Remote-Access-Credential, X-Adaptive-Throughput-Mbps, X-Adaptive-Throughput-Measured-At, Cache-Control, Pragma")
		}

		// Handle preflight requests
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// handleOptions handles OPTIONS requests for CORS preflight
func handleOptions(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// masterOnlySportsMutation keeps server-wide Sports configuration and channel
// mappings behind the same ownership boundary as the rest of the admin settings.
func masterOnlySportsMutation(handler http.HandlerFunc) http.Handler {
	return MasterOnlyMiddleware()(handler)
}

// RegisterOption customises Register without widening its positional signature.
type RegisterOption func(*registerOptions)

type registerOptions struct {
	unlocks        *profileunlock.Service
	security       SecuritySettingsFunc
	qualityPresets *handlers.QualityPresetsHandler
	streamLimit    func(profileID string) int
}

// WithQualityPresets lets apps list quality presets (for a picker while
// choosing a stream) and assign them to their profile or device.
func WithQualityPresets(h *handlers.QualityPresetsHandler) RegisterOption {
	return func(o *registerOptions) {
		o.qualityPresets = h
	}
}

// WithProfileUnlocks enables server-issued profile unlock tokens and, when the
// security.enforceProfilePins setting is on, server-side PIN enforcement.
func WithProfileUnlocks(unlocks *profileunlock.Service, security SecuritySettingsFunc) RegisterOption {
	return func(o *registerOptions) {
		o.unlocks = unlocks
		o.security = security
	}
}

// WithProfileStreamLimits tells the routes each profile's concurrent stream
// limit (0 for none), so a playback that names no profile cannot skip it.
func WithProfileStreamLimits(limit func(profileID string) int) RegisterOption {
	return func(o *registerOptions) {
		o.streamLimit = limit
	}
}

// Register mounts API endpoints onto the provided router.
func Register(
	r *mux.Router,
	settingsHandler *handlers.SettingsHandler,
	metadataHandler *handlers.MetadataHandler,
	indexerHandler *handlers.IndexerHandler,
	playbackHandler *handlers.PlaybackHandler,
	badStreamsHandler *handlers.BadStreamsHandler,
	prequeueHandler *handlers.PrequeueHandler,
	usenetHandler *handlers.UsenetHandler,
	debridHandler *handlers.DebridHandler,
	videoHandler *handlers.VideoHandler,
	usersHandler *handlers.UsersHandler,
	watchlistHandler *handlers.WatchlistHandler,
	customListsHandler *handlers.CustomListsHandler,
	displayListHandler *handlers.DisplayListHandler,
	historyHandler *handlers.HistoryHandler,
	debugHandler *handlers.DebugHandler,
	logsHandler *handlers.LogsHandler,
	liveHandler *handlers.LiveHandler,
	recordingsHandler *handlers.RecordingsHandler,
	localMediaHandler *handlers.LocalMediaHandler,
	epgHandler *handlers.EPGHandler,
	sportsHandler *handlers.SportsHandler,
	sportsLinksHandler *handlers.SportsLinksHandler,
	userSettingsHandler *handlers.UserSettingsHandler,
	subtitlesHandler *handlers.SubtitlesHandler,
	clientsHandler *handlers.ClientsHandler,
	contentPreferencesHandler *handlers.ContentPreferencesHandler,
	hiddenItemsHandler *handlers.HiddenItemsHandler,
	imageHandler *handlers.ImageHandler,
	startupHandler *handlers.StartupHandler,
	detailsBundleHandler *handlers.DetailsBundleHandler,
	calendarHandler *handlers.CalendarHandler,
	remoteAccessHandler *handlers.RemoteAccessHandler,
	prerollHandler *handlers.PrerollHandler,
	accountsSvc *accounts.Service,
	sessionsSvc *sessions.Service,
	usersSvc *users.Service,
	shareHandler *handlers.ShareHandler,
	watchRoomsHandler *handlers.WatchRoomsHandler,
	watchPartyHandler *handlers.WatchPartyHandler,
	homepageAPIKey string,
	latencyAdmin *handlers.PlaybackLatencyAdmin,
	opts ...RegisterOption,
) {
	rr := &routeRegistration{
		r:                         r,
		settingsHandler:           settingsHandler,
		metadataHandler:           metadataHandler,
		indexerHandler:            indexerHandler,
		playbackHandler:           playbackHandler,
		badStreamsHandler:         badStreamsHandler,
		prequeueHandler:           prequeueHandler,
		usenetHandler:             usenetHandler,
		debridHandler:             debridHandler,
		videoHandler:              videoHandler,
		usersHandler:              usersHandler,
		watchlistHandler:          watchlistHandler,
		customListsHandler:        customListsHandler,
		displayListHandler:        displayListHandler,
		historyHandler:            historyHandler,
		debugHandler:              debugHandler,
		logsHandler:               logsHandler,
		liveHandler:               liveHandler,
		recordingsHandler:         recordingsHandler,
		localMediaHandler:         localMediaHandler,
		epgHandler:                epgHandler,
		sportsHandler:             sportsHandler,
		sportsLinksHandler:        sportsLinksHandler,
		userSettingsHandler:       userSettingsHandler,
		subtitlesHandler:          subtitlesHandler,
		clientsHandler:            clientsHandler,
		contentPreferencesHandler: contentPreferencesHandler,
		hiddenItemsHandler:        hiddenItemsHandler,
		imageHandler:              imageHandler,
		startupHandler:            startupHandler,
		detailsBundleHandler:      detailsBundleHandler,
		calendarHandler:           calendarHandler,
		remoteAccessHandler:       remoteAccessHandler,
		prerollHandler:            prerollHandler,
		accountsSvc:               accountsSvc,
		sessionsSvc:               sessionsSvc,
		usersSvc:                  usersSvc,
		shareHandler:              shareHandler,
		watchRoomsHandler:         watchRoomsHandler,
		watchPartyHandler:         watchPartyHandler,
		homepageAPIKey:            homepageAPIKey,
		opts:                      opts,
	}
	rr.registerAuthAndAccounts()
	rr.registerMetadataAndPlayback()
	rr.registerLiveSportsSharing()
	rr.registerDebugAndProfiles()
	rr.registerProfileHistory()
}

// routeRegistration carries what the phases of Register share.
type routeRegistration struct {
	r                         *mux.Router
	settingsHandler           *handlers.SettingsHandler
	metadataHandler           *handlers.MetadataHandler
	indexerHandler            *handlers.IndexerHandler
	playbackHandler           *handlers.PlaybackHandler
	badStreamsHandler         *handlers.BadStreamsHandler
	prequeueHandler           *handlers.PrequeueHandler
	usenetHandler             *handlers.UsenetHandler
	debridHandler             *handlers.DebridHandler
	videoHandler              *handlers.VideoHandler
	usersHandler              *handlers.UsersHandler
	watchlistHandler          *handlers.WatchlistHandler
	customListsHandler        *handlers.CustomListsHandler
	displayListHandler        *handlers.DisplayListHandler
	historyHandler            *handlers.HistoryHandler
	debugHandler              *handlers.DebugHandler
	logsHandler               *handlers.LogsHandler
	liveHandler               *handlers.LiveHandler
	recordingsHandler         *handlers.RecordingsHandler
	localMediaHandler         *handlers.LocalMediaHandler
	epgHandler                *handlers.EPGHandler
	sportsHandler             *handlers.SportsHandler
	sportsLinksHandler        *handlers.SportsLinksHandler
	userSettingsHandler       *handlers.UserSettingsHandler
	subtitlesHandler          *handlers.SubtitlesHandler
	clientsHandler            *handlers.ClientsHandler
	contentPreferencesHandler *handlers.ContentPreferencesHandler
	hiddenItemsHandler        *handlers.HiddenItemsHandler
	imageHandler              *handlers.ImageHandler
	startupHandler            *handlers.StartupHandler
	detailsBundleHandler      *handlers.DetailsBundleHandler
	calendarHandler           *handlers.CalendarHandler
	remoteAccessHandler       *handlers.RemoteAccessHandler
	prerollHandler            *handlers.PrerollHandler
	accountsSvc               *accounts.Service
	sessionsSvc               *sessions.Service
	usersSvc                  *users.Service
	shareHandler              *handlers.ShareHandler
	watchRoomsHandler         *handlers.WatchRoomsHandler
	watchPartyHandler         *handlers.WatchPartyHandler
	homepageAPIKey            string
	opts                      []RegisterOption
	api                       *mux.Router
	profileCreateLimiter      *IPRateLimiter
	pinVerifyLimiter          *IPRateLimiter
	probeLimiter              *IPRateLimiter
	hlsStartLimiter           *IPRateLimiter
	liveStartLimiter          *IPRateLimiter
	protected                 *mux.Router
	profileProtected          *mux.Router
	adminRouter               *mux.Router
	pprofRouter               *mux.Router
}

// RegisterTraktRoutes registers Trakt account management API endpoints.
func RegisterTraktRoutes(r *mux.Router, traktHandler *handlers.TraktAccountsHandler, sessionsSvc *sessions.Service, accountsSvc *accounts.Service) {
	api := r.PathPrefix("/api/trakt").Subrouter()
	api.Use(corsMiddleware)
	api.Use(AccountAuthMiddleware(sessionsSvc, accountsSvc))

	// Trakt accounts management
	api.HandleFunc("/accounts", traktHandler.ListAccounts).Methods(http.MethodGet)
	api.HandleFunc("/accounts", traktHandler.CreateAccount).Methods(http.MethodPost)
	api.HandleFunc("/accounts", handleOptions).Methods(http.MethodOptions)
	api.HandleFunc("/accounts/{accountID}", traktHandler.GetAccount).Methods(http.MethodGet)
	api.HandleFunc("/accounts/{accountID}", traktHandler.UpdateAccount).Methods(http.MethodPatch)
	api.HandleFunc("/accounts/{accountID}", traktHandler.DeleteAccount).Methods(http.MethodDelete)
	api.HandleFunc("/accounts/{accountID}", handleOptions).Methods(http.MethodOptions)
	api.HandleFunc("/accounts/{accountID}/auth/start", traktHandler.StartAuth).Methods(http.MethodPost)
	api.HandleFunc("/accounts/{accountID}/auth/start", handleOptions).Methods(http.MethodOptions)
	api.HandleFunc("/accounts/{accountID}/auth/check/{deviceCode}", traktHandler.CheckAuth).Methods(http.MethodGet)
	api.HandleFunc("/accounts/{accountID}/auth/check/{deviceCode}", handleOptions).Methods(http.MethodOptions)
	api.HandleFunc("/accounts/{accountID}/disconnect", traktHandler.Disconnect).Methods(http.MethodPost)
	api.HandleFunc("/accounts/{accountID}/disconnect", handleOptions).Methods(http.MethodOptions)
	api.HandleFunc("/accounts/{accountID}/scrobbling", traktHandler.SetScrobbling).Methods(http.MethodPost)
	api.HandleFunc("/accounts/{accountID}/scrobbling", handleOptions).Methods(http.MethodOptions)
	api.HandleFunc("/accounts/{accountID}/history", traktHandler.GetHistory).Methods(http.MethodGet)
	api.HandleFunc("/accounts/{accountID}/history", handleOptions).Methods(http.MethodOptions)
}
