package handlers

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	metadatapkg "novastream/services/metadata"

	"github.com/gorilla/mux"
)

// DetailsBundleHandler serves a combined details-page payload to reduce the
// number of HTTP round-trips when the frontend opens a title details screen.
// All sub-fetches are performed concurrently.
type DetailsBundleHandler struct {
	metadata     metadataService
	history      historyService
	contentPrefs contentPreferencesService
	users        userService
	cfgManager   *config.Manager
	userSettings userSettingsProvider
	watchlist    watchlistMembership
	kidsGate     detailsKidsGate
}

// detailsKidsGate applies kids-profile limits to the details page: the
// opened title must be allowed and similar titles are filtered.
type detailsKidsGate interface {
	KidsAllowsTitle(ctx context.Context, userID string, title models.Title) bool
	FilterTitlesForKids(ctx context.Context, userID string, titles []models.Title) []models.Title
}

// SetKidsGate installs kids-profile enforcement for details responses.
func (h *DetailsBundleHandler) SetKidsGate(gate detailsKidsGate) {
	h.kidsGate = gate
}

// kidsBlocked reports (and writes a 403) when the resolved title is outside
// a kids profile's limits.
func (h *DetailsBundleHandler) kidsBlocked(w http.ResponseWriter, r *http.Request, userID, contentType, titleID, imdbID string, tvdbID, tmdbID int64, series *models.SeriesDetails, movie *models.Title) bool {
	if h.kidsGate == nil {
		return false
	}
	mediaType := "movie"
	if contentType == "series" {
		mediaType = "series"
	}
	title := kidsTitleFromQuery(mediaType, titleID, imdbID, tmdbID, tvdbID)
	if series != nil {
		title = series.Title
	} else if movie != nil {
		title = *movie
	}
	if title.MediaType == "" {
		title.MediaType = mediaType
	}
	if h.kidsGate.KidsAllowsTitle(r.Context(), userID, title) {
		return false
	}
	writeKidsTitleBlocked(w)
	return true
}

// movieWatchState answers "is this movie marked watched?" across ID forms.
// Optional on the history service, so lighter fakes need not implement it.
type movieWatchState interface {
	IsMovieWatched(userID, itemID string, externalIDs map[string]string) bool
}

// watchlistMembership answers "is this title on the profile's watchlist?"
// with the watchlist's own identity matching.
type watchlistMembership interface {
	Contains(userID, mediaType, id string, externalIDs map[string]string) bool
}

type seriesDetailsLiteProvider interface {
	SeriesDetailsLite(context.Context, models.SeriesDetailsQuery) (*models.SeriesDetails, error)
}

type localizedMetadataProvider interface {
	WithLanguage(string) *metadatapkg.Service
}

// NewDetailsBundleHandler constructs a DetailsBundleHandler.
func NewDetailsBundleHandler(
	metadata metadataService,
	history historyService,
	contentPrefs contentPreferencesService,
	users userService,
) *DetailsBundleHandler {
	return &DetailsBundleHandler{
		metadata:     metadata,
		history:      history,
		contentPrefs: contentPrefs,
		users:        users,
	}
}

func (h *DetailsBundleHandler) SetConfigManager(cfg *config.Manager) {
	h.cfgManager = cfg
}

func (h *DetailsBundleHandler) SetUserSettingsProvider(provider userSettingsProvider) {
	h.userSettings = provider
}

func (h *DetailsBundleHandler) SetWatchlistService(service watchlistMembership) {
	h.watchlist = service
}

func (h *DetailsBundleHandler) metadataForUser(userID string) metadataService {
	if h.metadata == nil || h.cfgManager == nil {
		return h.metadata
	}
	localized, ok := h.metadata.(localizedMetadataProvider)
	if !ok {
		return h.metadata
	}
	settings, err := h.cfgManager.Load()
	if err != nil {
		return h.metadata
	}
	language := settings.Metadata.EffectivePrimaryLanguage()
	if h.userSettings != nil && strings.TrimSpace(userID) != "" {
		if profileSettings, err := h.userSettings.Get(userID); err == nil && profileSettings != nil {
			if profileLanguage := strings.TrimSpace(profileSettings.Metadata.PrimaryLanguage); profileLanguage != "" {
				for _, enabled := range settings.Metadata.Language {
					if strings.EqualFold(strings.TrimSpace(enabled), profileLanguage) {
						language = strings.TrimSpace(enabled)
						break
					}
				}
			}
		}
	}
	return localized.WithLanguage(language)
}

// DetailsBundleResponse is the combined payload returned by
// GET /api/users/{userID}/details-bundle.
type DetailsBundleResponse struct {
	SeriesDetails     *models.SeriesDetails     `json:"seriesDetails"`
	MovieDetails      *models.Title             `json:"movieDetails"`
	Similar           []models.Title            `json:"similar"`
	Trailers          *models.TrailerResponse   `json:"trailers"`
	ContentPreference *models.ContentPreference `json:"contentPreference"`
	WatchState        *models.SeriesWatchState  `json:"watchState"`
	PlaybackProgress  []models.PlaybackProgress `json:"playbackProgress"`

	// UpNextEpisode (series only) is the episode the page should offer to play:
	// watchState.nextEpisode when the user has history, otherwise the first
	// episode of the first regular season. Carries a canonical itemId.
	UpNextEpisode *models.EpisodeReference `json:"upNextEpisode,omitempty"`
	// Resume is the server resume decision for the primary playable item: the
	// movie, or UpNextEpisode for series. Present (eligible=false) even when
	// there is no progress, so clients need no thresholds of their own.
	Resume *models.ResumeState `json:"resume,omitempty"`
	// InWatchlist says whether the title is on the profile's watchlist, matched
	// across ID forms. Absent when the server has no watchlist service.
	InWatchlist *bool `json:"inWatchlist,omitempty"`
	// Watched says whether a movie is marked watched, matched across ID forms.
	// Movies only (series carry per-episode watched); absent on older servers.
	Watched *bool `json:"watched,omitempty"`
}

// DetailsShellResponse is a lightweight early payload returned by
// GET /api/users/{userID}/details-shell so the frontend can start artwork and
// title rendering while the heavier details bundle is still loading.
type DetailsShellResponse struct {
	SeriesDetails *models.SeriesDetails `json:"seriesDetails"`
	MovieDetails  *models.Title         `json:"movieDetails"`
}

func validateDetailsUser(r *http.Request, users userService) (string, bool) {
	vars := mux.Vars(r)
	userID := strings.TrimSpace(vars["userID"])
	if userID == "" {
		return "", false
	}
	if users != nil && !users.Exists(userID) {
		return userID, false
	}
	return userID, true
}

func writeCompressedJSON(w http.ResponseWriter, r *http.Request, payload any, logPrefix string) {
	payloadStart := time.Now()
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}

	rawSize := len(body)
	encoding := "identity"
	w.Header().Set("Content-Type", "application/json")

	if rawSize >= 8*1024 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		var compressed bytes.Buffer
		gz := gzip.NewWriter(&compressed)
		if _, err := gz.Write(body); err == nil && gz.Close() == nil {
			encoding = "gzip"
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Vary", "Accept-Encoding")
			log.Printf(
				"[%s timing] payload: raw=%dB gzip=%dB marshal=%dms encoding=%s",
				logPrefix,
				rawSize,
				compressed.Len(),
				time.Since(payloadStart).Milliseconds(),
				encoding,
			)
			_, _ = w.Write(compressed.Bytes())
			return
		}
	}

	log.Printf(
		"[%s timing] payload: raw=%dB marshal=%dms encoding=%s",
		logPrefix,
		rawSize,
		time.Since(payloadStart).Milliseconds(),
		encoding,
	)

	_, _ = w.Write(body)
}

func parseDetailsRequest(r *http.Request) (contentType, titleID, name, imdbID string, year, season int, tvdbID, tmdbID int64) {
	query := r.URL.Query()
	contentType = strings.ToLower(strings.TrimSpace(query.Get("type")))
	titleID = strings.TrimSpace(query.Get("titleId"))
	name = strings.TrimSpace(query.Get("name"))
	imdbID = strings.TrimSpace(query.Get("imdbId"))
	year = trimAndParseInt(query.Get("year"))
	season = trimAndParseInt(query.Get("season"))
	tvdbID = trimAndParseInt64(query.Get("tvdbId"))
	tmdbID = trimAndParseInt64(query.Get("tmdbId"))
	return
}

// resolveSeasonType picks the active episode ordering for a series details
// request: an explicit ?seasonType= query param wins (the client just toggled),
// otherwise the user's stored per-series preference is applied.
func (h *DetailsBundleHandler) resolveSeasonType(r *http.Request, userID string, tvdbID int64) string {
	if st := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("seasonType"))); st != "" {
		return st
	}
	if h.history == nil || tvdbID <= 0 {
		return ""
	}
	st, err := h.history.GetSeriesOrdering(userID, tvdbID)
	if err != nil {
		return ""
	}
	return st
}

// GetDetailsShell returns lightweight title metadata so the client can begin
// artwork/logo work before the full details bundle completes.
func (h *DetailsBundleHandler) GetDetailsShell(w http.ResponseWriter, r *http.Request) {
	userID, ok := validateDetailsUser(r, h.users)
	if !ok {
		if userID == "" {
			http.Error(w, "user id is required", http.StatusBadRequest)
		} else {
			http.Error(w, "user not found", http.StatusNotFound)
		}
		return
	}

	contentType, titleID, name, imdbID, year, _, tvdbID, tmdbID := parseDetailsRequest(r)
	metadataSvc := h.metadataForUser(userID)
	shellStart := time.Now()
	resp := DetailsShellResponse{}

	switch contentType {
	case "series":
		query := models.SeriesDetailsQuery{
			TitleID:    titleID,
			Name:       name,
			Year:       year,
			TVDBID:     tvdbID,
			TMDBID:     tmdbID,
			SeasonType: h.resolveSeasonType(r, userID, tvdbID),
		}

		start := time.Now()
		if liteProvider, ok := metadataSvc.(seriesDetailsLiteProvider); ok {
			details, err := liteProvider.SeriesDetailsLite(r.Context(), query)
			log.Printf("[details-shell timing] series lite: %dms (err=%v)", time.Since(start).Milliseconds(), err)
			if err == nil {
				resp.SeriesDetails = details
				break
			}
			log.Printf("[details-shell] series lite error, falling back to full details: %v", err)
		}

		start = time.Now()
		details, err := metadataSvc.SeriesDetails(r.Context(), query)
		log.Printf("[details-shell timing] series details fallback: %dms (err=%v)", time.Since(start).Milliseconds(), err)
		if err != nil {
			log.Printf("[details-shell] series shell error: %v", err)
		} else {
			resp.SeriesDetails = details
		}
	case "movie":
		start := time.Now()
		details, err := metadataSvc.MovieDetails(r.Context(), models.MovieDetailsQuery{
			TitleID: titleID,
			Name:    name,
			Year:    year,
			IMDBID:  imdbID,
			TMDBID:  tmdbID,
			TVDBID:  tvdbID,
		})
		log.Printf("[details-shell timing] movie details: %dms (err=%v)", time.Since(start).Milliseconds(), err)
		if err != nil {
			log.Printf("[details-shell] movie shell error: %v", err)
		} else {
			resp.MovieDetails = details
		}
	default:
		http.Error(w, "type must be series or movie", http.StatusBadRequest)
		return
	}

	if h.kidsBlocked(w, r, userID, contentType, titleID, imdbID, tvdbID, tmdbID, resp.SeriesDetails, resp.MovieDetails) {
		return
	}
	log.Printf("[details-shell timing] TOTAL: %dms (type=%s, titleId=%s)", time.Since(shellStart).Milliseconds(), contentType, titleID)
	writeCompressedJSON(w, r, resp, "details-shell")
}
