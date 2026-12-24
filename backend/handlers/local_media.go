package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/kids"
	"novastream/services/libraryaccess"
	"novastream/services/localmedia"
	"novastream/services/remotemedia"

	"github.com/gorilla/mux"
)

type localMediaService interface {
	GetItem(ctx context.Context, itemID string) (*models.LocalMediaItem, error)
	ProbeItemForPlayback(ctx context.Context, item *models.LocalMediaItem) (*models.LocalMediaProbe, error)
	ListLibraries(ctx context.Context) ([]models.LocalMediaLibrary, error)
	ListGroups(ctx context.Context, libraryID string, query models.LocalMediaItemListQuery) (*models.LocalMediaGroupListResult, error)
	FindMatches(ctx context.Context, query models.LocalMediaMatchQuery) ([]models.LocalMediaMatchedGroup, error)
	FindLibraryCopies(ctx context.Context, query models.LocalMediaMatchQuery, season, episode, absolute int) ([]localmedia.LibraryCopy, error)
}

type localMediaUsersProvider interface {
	BelongsToAccount(profileID, accountID string) bool
	Get(id string) (models.User, bool)
}

type LocalMediaHandler struct {
	service         localMediaService
	usersSvc        localMediaUsersProvider
	transmuxEnabled bool

	metadata     metadataService
	cfgManager   *config.Manager
	userSettings userSettingsProvider
	remote       *remotemedia.Service
	access       *libraryaccess.Service
	nzbResolver  NZBFileResolver
	nzbProber    VideoFullProber
}

func (h *LocalMediaHandler) SetRemoteMediaService(service *remotemedia.Service) { h.remote = service }
func (h *LocalMediaHandler) SetLibraryAccessService(service *libraryaccess.Service) {
	h.access = service
}

func NewLocalMediaHandler(service localMediaService, usersSvc localMediaUsersProvider, transmuxEnabled bool) *LocalMediaHandler {
	return &LocalMediaHandler{
		service:         service,
		usersSvc:        usersSvc,
		transmuxEnabled: transmuxEnabled,
	}
}

// SetMetadataLanguageProviders wires the metadata service and language sources
// used to re-localize artwork on group listings for the requesting profile.
func (h *LocalMediaHandler) SetMetadataLanguageProviders(metadata metadataService, cfg *config.Manager, userSettings userSettingsProvider) {
	h.metadata = metadata
	h.cfgManager = cfg
	h.userSettings = userSettings
}

func (h *LocalMediaHandler) ListLibraries(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "local media service unavailable", http.StatusServiceUnavailable)
		return
	}
	libraries, err := h.service.ListLibraries(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if libraries == nil {
		libraries = []models.LocalMediaLibrary{}
	}
	for i := range libraries {
		libraries[i].SourceType = models.MediaSourceLocal
		libraries[i].SourceName = "Local"
	}
	if h.remote != nil {
		remoteLibraries, remoteErr := h.remote.ListLibraries(r.Context())
		if remoteErr != nil {
			http.Error(w, remoteErr.Error(), http.StatusInternalServerError)
			return
		}
		for _, remote := range remoteLibraries {
			libraries = append(libraries, models.LocalMediaLibrary{ID: remote.ID, Name: remote.Name, Type: remote.Type, CreatedAt: remote.CreatedAt, UpdatedAt: remote.UpdatedAt, LastScanStartedAt: remote.LastSyncStartedAt, LastScanFinishedAt: remote.LastSyncFinishedAt, LastScanStatus: remote.LastSyncStatus, LastScanError: remote.LastSyncError, LastScanTotal: remote.LastSyncTotal, LastScanDiscovered: remote.LastSyncTotal, LastScanMatched: remote.LastSyncTotal, SourceType: remote.Provider, SourceName: strings.Title(remote.Provider), SourceServerName: remote.ServerName})
		}
	}
	if h.access != nil {
		accountID, profileID, isMaster, ok := h.librarySubject(w, r)
		if !ok {
			return
		}
		filtered := libraries[:0]
		for _, library := range libraries {
			allowed, accessErr := h.access.CanAccess(r.Context(), library.ID, accountID, profileID, isMaster)
			if accessErr != nil {
				http.Error(w, accessErr.Error(), http.StatusInternalServerError)
				return
			}
			if allowed {
				filtered = append(filtered, library)
			}
		}
		libraries = filtered
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(libraries)
}

// librarySubject tells for whom libraries are asked. A master may act for any
// profile, but one of another account sees only what that account may see.
func (h *LocalMediaHandler) librarySubject(w http.ResponseWriter, r *http.Request) (accountID, profileID string, isMaster, ok bool) {
	accountID = auth.GetAccountID(r)
	isMaster = auth.IsMaster(r)
	profileID = strings.TrimSpace(r.URL.Query().Get("profileId"))
	if profileID == "" {
		profileID = strings.TrimSpace(r.URL.Query().Get("userId"))
	}
	if profileID == "" {
		return accountID, profileID, isMaster, true
	}
	if isMaster {
		if h.usersSvc != nil {
			if user, found := h.usersSvc.Get(profileID); found && user.AccountID != "" && user.AccountID != accountID {
				return user.AccountID, profileID, false, true
			}
		}
		return accountID, profileID, true, true
	}
	if accountID == "" || h.usersSvc == nil || !h.usersSvc.BelongsToAccount(profileID, accountID) {
		http.Error(w, "library not found", http.StatusNotFound)
		return "", "", false, false
	}
	return accountID, profileID, false, true
}

func (h *LocalMediaHandler) requireLibraryAccess(w http.ResponseWriter, r *http.Request, libraryID string) bool {
	if h.access == nil {
		return true
	}
	accountID, profileID, isMaster, ok := h.librarySubject(w, r)
	if !ok {
		return false
	}
	allowed, err := h.access.CanAccess(r.Context(), libraryID, accountID, profileID, isMaster)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	if !allowed {
		http.Error(w, "library not found", http.StatusNotFound)
		return false
	}
	return true
}

// kidsRatingCaps resolves the (movie, tv) rating caps for the requesting
// profile when it is a kids profile in rating mode. Returns empty strings when
// no rating restriction applies.
func (h *LocalMediaHandler) kidsRatingCaps(r *http.Request) (movieRating, tvRating string) {
	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	if profileID == "" {
		profileID = strings.TrimSpace(r.URL.Query().Get("userId"))
	}
	return h.profileKidsRatingCaps(profileID)
}

// profileKidsRatingCaps are a kids profile's rating caps ("" when none).
func (h *LocalMediaHandler) profileKidsRatingCaps(profileID string) (movieRating, tvRating string) {
	if h.usersSvc == nil || profileID == "" {
		return "", ""
	}
	user, ok := h.usersSvc.Get(profileID)
	if ok && isCuratedKidsUser(user) {
		// Curated (content_list) profiles may only see their allowed lists,
		// which library items cannot be matched against here: hide them all.
		return kidsBlockAllRating, kidsBlockAllRating
	}
	if !ok || !user.IsKidsProfile || user.KidsMode != "rating" {
		return "", ""
	}
	movieRating = user.KidsMaxMovieRating
	tvRating = user.KidsMaxTVRating
	if movieRating == "" && tvRating == "" && user.KidsMaxRating != "" {
		movieRating = user.KidsMaxRating
		tvRating = user.KidsMaxRating
	}
	return movieRating, tvRating
}

func (h *LocalMediaHandler) ListGroups(w http.ResponseWriter, r *http.Request) {
	libraryID := strings.TrimSpace(mux.Vars(r)["libraryID"])
	if libraryID == "" {
		http.Error(w, "missing library ID", http.StatusBadRequest)
		return
	}
	if !h.requireLibraryAccess(w, r, libraryID) {
		return
	}
	if h.service == nil {
		http.Error(w, "local media service unavailable", http.StatusServiceUnavailable)
		return
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("offset")))

	// Apply kids profile rating caps so restricted profiles never see local
	// content above their limit (or content we can't verify a rating for).
	maxMovieRating, maxTVRating := h.kidsRatingCaps(r)

	log.Printf("[localmedia] ListGroups: libraryID=%s limit=%d offset=%d filter=%q sort=%q", libraryID, limit, offset, r.URL.Query().Get("filter"), r.URL.Query().Get("sort"))
	t0 := time.Now()
	listQuery := models.LocalMediaItemListQuery{
		Filter:         r.URL.Query().Get("filter"),
		Sort:           r.URL.Query().Get("sort"),
		Dir:            r.URL.Query().Get("dir"),
		Query:          r.URL.Query().Get("query"),
		MediaType:      r.URL.Query().Get("mediaType"),
		Alphabet:       r.URL.Query().Get("alphabet"),
		Limit:          limit,
		Offset:         offset,
		IncludeCards:   strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include")), "cards"),
		MaxMovieRating: maxMovieRating,
		MaxTVRating:    maxTVRating,
	}
	var groups *models.LocalMediaGroupListResult
	var err error
	if h.remote != nil {
		if remoteLibrary, remoteErr := h.remote.GetLibrary(r.Context(), libraryID); remoteErr != nil {
			err = remoteErr
		} else if remoteLibrary != nil {
			groups, err = h.remote.ListGroups(r.Context(), libraryID, listQuery)
		}
	}
	if groups == nil && err == nil {
		groups, err = h.service.ListGroups(r.Context(), libraryID, listQuery)
	}
	if err != nil {
		log.Printf("[localmedia] ListGroups: libraryID=%s error after %s: %v", libraryID, time.Since(t0).Round(time.Millisecond), err)
		switch {
		case errors.Is(err, localmedia.ErrLibraryNotFound):
			http.Error(w, "library not found", http.StatusNotFound)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	if groups == nil {
		groups = &models.LocalMediaGroupListResult{Groups: []models.LocalMediaItemGroup{}}
	}

	// Stored local-media metadata (including poster artwork) is resolved once at
	// scan time in the global metadata language. Re-localize artwork for profiles
	// whose effective language differs so shelves match the profile's setting.
	h.localizeGroupArtwork(r, groups.Groups)

	log.Printf("[localmedia] ListGroups: libraryID=%s returned %d groups (total=%d) in %s", libraryID, len(groups.Groups), groups.Total, time.Since(t0).Round(time.Millisecond))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(groups)
}

// localizeGroupArtwork actively fetches localized TMDB artwork for each group
// when the requesting profile's metadata language differs from the global
// default the stored artwork was resolved in. It is a no-op for default-language
// profiles so the common path keeps serving the baked-in artwork.
func (h *LocalMediaHandler) localizeGroupArtwork(r *http.Request, groups []models.LocalMediaItemGroup) {
	if len(groups) == 0 || h.metadata == nil || h.cfgManager == nil {
		return
	}
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		userID = strings.TrimSpace(r.URL.Query().Get("profileId"))
	}
	if userID == "" {
		return
	}
	settings, err := h.cfgManager.Load()
	if err != nil {
		return
	}
	if _, isDefault := resolveMetadataLanguage(settings, h.userSettings, userID); isDefault {
		return
	}
	svc := metadataServiceForUser(h.metadata, h.cfgManager, h.userSettings, userID)
	if svc == nil {
		return
	}

	const maxConcurrent = 5
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	for i := range groups {
		g := &groups[i]
		if g.TMDBID <= 0 && g.TVDBID <= 0 && strings.TrimSpace(g.IMDBID) == "" {
			continue
		}
		wg.Add(1)
		go func(g *models.LocalMediaItemGroup) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			mediaType := "series"
			if g.LibraryType == models.LocalMediaLibraryTypeMovie {
				mediaType = "movie"
			}
			title := models.Title{
				MediaType:    mediaType,
				TMDBID:       g.TMDBID,
				TVDBID:       g.TVDBID,
				IMDBID:       g.IMDBID,
				Poster:       g.Poster,
				TextPoster:   g.TextPoster,
				Backdrop:     g.Backdrop,
				TextBackdrop: g.TextBackdrop,
			}
			if svc.ApplyLocalizedArtwork(r.Context(), &title) {
				g.Poster = title.Poster
				g.TextPoster = title.TextPoster
				g.Backdrop = title.Backdrop
				g.TextBackdrop = title.TextBackdrop
				if title.TMDBID > 0 {
					g.TMDBID = title.TMDBID
				}
			}
		}(g)
	}
	wg.Wait()
}

func (h *LocalMediaHandler) FindMatches(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		http.Error(w, "local media service unavailable", http.StatusServiceUnavailable)
		return
	}

	year, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("year")))
	matches, err := h.service.FindMatches(r.Context(), models.LocalMediaMatchQuery{
		MediaType: strings.TrimSpace(r.URL.Query().Get("mediaType")),
		TitleID:   strings.TrimSpace(r.URL.Query().Get("titleId")),
		Title:     strings.TrimSpace(r.URL.Query().Get("title")),
		Year:      year,
		IMDBID:    strings.TrimSpace(r.URL.Query().Get("imdbId")),
		TMDBID:    strings.TrimSpace(r.URL.Query().Get("tmdbId")),
		TVDBID:    strings.TrimSpace(r.URL.Query().Get("tvdbId")),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if matches == nil {
		matches = []models.LocalMediaMatchedGroup{}
	}
	if h.remote != nil {
		remoteMatches, remoteErr := h.remote.FindMatches(r.Context(), models.LocalMediaMatchQuery{MediaType: strings.TrimSpace(r.URL.Query().Get("mediaType")), TitleID: strings.TrimSpace(r.URL.Query().Get("titleId")), Title: strings.TrimSpace(r.URL.Query().Get("title")), Year: year, IMDBID: strings.TrimSpace(r.URL.Query().Get("imdbId")), TMDBID: strings.TrimSpace(r.URL.Query().Get("tmdbId")), TVDBID: strings.TrimSpace(r.URL.Query().Get("tvdbId"))})
		if remoteErr != nil {
			http.Error(w, remoteErr.Error(), http.StatusInternalServerError)
			return
		}
		matches = append(matches, remoteMatches...)
	}
	if h.access != nil {
		accountID, profileID, isMaster, ok := h.librarySubject(w, r)
		if !ok {
			return
		}
		filtered := matches[:0]
		for _, match := range matches {
			allowed, accessErr := h.access.CanAccess(r.Context(), match.LibraryID, accountID, profileID, isMaster)
			if accessErr != nil {
				http.Error(w, accessErr.Error(), http.StatusInternalServerError)
				return
			}
			if allowed {
				filtered = append(filtered, match)
			}
		}
		matches = filtered
	}
	// The same kids rating caps the library listings apply, for local, Plex and
	// Jellyfin matches alike.
	if maxMovieRating, maxTVRating := h.kidsRatingCaps(r); maxMovieRating != "" || maxTVRating != "" {
		filtered := matches[:0]
		for _, match := range matches {
			if kids.IsLibraryGroupAllowed(match.Group, maxMovieRating, maxTVRating) {
				filtered = append(filtered, match)
			}
		}
		matches = filtered
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(matches)
}
