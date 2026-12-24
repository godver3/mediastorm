package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/kids"
	"novastream/services/localmedia"
	"novastream/services/remotemedia"

	"github.com/gorilla/mux"
)

func (h *LocalMediaHandler) GetPlayback(w http.ResponseWriter, r *http.Request) {
	itemID := strings.TrimSpace(mux.Vars(r)["itemID"])
	if itemID == "" {
		http.Error(w, "missing item ID", http.StatusBadRequest)
		return
	}
	if h.service == nil {
		http.Error(w, "local media service unavailable", http.StatusServiceUnavailable)
		return
	}

	profileID := strings.TrimSpace(r.URL.Query().Get("profileId"))
	profileName := strings.TrimSpace(r.URL.Query().Get("profileName"))
	if profileID != "" && !auth.IsMaster(r) { // a master may act for any profile
		accountID := auth.GetAccountID(r)
		if accountID == "" || h.usersSvc == nil || !h.usersSvc.BelongsToAccount(profileID, accountID) {
			http.Error(w, "profile not found", http.StatusNotFound)
			return
		}
	}
	if h.access != nil {
		libraryID, accessErr := h.access.LibraryIDForItem(r.Context(), itemID)
		if accessErr != nil {
			http.Error(w, accessErr.Error(), http.StatusInternalServerError)
			return
		}
		if libraryID != "" && !h.requireLibraryAccess(w, r, libraryID) {
			return
		}
	}

	item, err := h.service.GetItem(r.Context(), itemID)
	if errors.Is(err, localmedia.ErrItemNotFound) && h.remote != nil {
		playback, remoteErr := h.remote.Playback(r.Context(), itemID)
		if remoteErr == nil {
			if playbackURL, parseErr := url.Parse(playback.StreamURL); parseErr == nil {
				query := playbackURL.Query()
				if profileID != "" {
					query.Set("profileId", profileID)
				}
				if profileName != "" {
					query.Set("profileName", profileName)
				}
				playbackURL.RawQuery = query.Encode()
				playback.StreamURL = playbackURL.String()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(playback)
			return
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, localmedia.ErrItemNotFound), errors.Is(err, localmedia.ErrLibraryNotFound):
			http.Error(w, "local media item not found", http.StatusNotFound)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	streamPath, probe, err := h.playbackSource(r.Context(), profileID, item)
	if err != nil {
		log.Printf("[localmedia] playback probe failed item=%s file=%q err=%v", item.ID, item.FilePath, err)
		writePlaybackSourceError(w, err)
		return
	}
	item.Probe = probe

	query := url.Values{}
	query.Set("path", streamPath)
	query.Set("transmux", "0")
	if profileID != "" {
		query.Set("profileId", profileID)
	}
	if profileName != "" {
		query.Set("profileName", profileName)
	}

	displayName := strings.TrimSpace(item.MatchedName)
	if displayName == "" {
		displayName = strings.TrimSpace(item.DetectedTitle)
	}
	if displayName == "" {
		displayName = strings.TrimSpace(item.FileName)
	}
	if displayName == "" {
		displayName = filepath.Base(strings.TrimSpace(item.FilePath))
	}
	if displayName != "" {
		query.Set("displayName", displayName)
	}

	titleID := strings.TrimSpace(item.MatchedTitleID)
	title := displayName
	seriesTitle := ""
	year := item.MatchedYear
	posterURL := ""
	backdropURL := ""
	episodeImageURL := ""
	externalIDs := make(map[string]string)

	if item.Metadata != nil {
		if strings.TrimSpace(item.Metadata.ID) != "" {
			titleID = strings.TrimSpace(item.Metadata.ID)
		}
		if strings.TrimSpace(item.Metadata.Name) != "" {
			title = strings.TrimSpace(item.Metadata.Name)
		}
		if item.Metadata.Year > 0 {
			year = item.Metadata.Year
		}
		if item.Metadata.Poster != nil {
			posterURL = item.Metadata.Poster.URL
		}
		if item.Metadata.Backdrop != nil {
			backdropURL = item.Metadata.Backdrop.URL
		}
		if item.Metadata.IMDBID != "" {
			externalIDs["imdb"] = item.Metadata.IMDBID
		}
		if item.Metadata.TMDBID > 0 {
			externalIDs["tmdb"] = strconv.FormatInt(item.Metadata.TMDBID, 10)
		}
		if item.Metadata.TVDBID > 0 {
			externalIDs["tvdb"] = strconv.FormatInt(item.Metadata.TVDBID, 10)
		}
	}

	if item.ExternalIDs != nil {
		if item.ExternalIDs.IMDB != "" && externalIDs["imdb"] == "" {
			externalIDs["imdb"] = item.ExternalIDs.IMDB
		}
		if item.ExternalIDs.TMDB != "" && externalIDs["tmdb"] == "" {
			externalIDs["tmdb"] = item.ExternalIDs.TMDB
		}
		if item.ExternalIDs.TVDB != "" && externalIDs["tvdb"] == "" {
			externalIDs["tvdb"] = item.ExternalIDs.TVDB
		}
	}

	if item.LibraryType == models.LocalMediaLibraryTypeShow || item.SeasonNumber > 0 || item.EpisodeNumber > 0 {
		seriesTitle = title
	}
	if item.EpisodeImage != nil {
		episodeImageURL = item.EpisodeImage.URL
	}
	if title == "" {
		title = displayName
	}

	mediaType := strings.TrimSpace(item.MatchedMediaType)
	if mediaType == "" || mediaType == models.LocalMediaClearedMatch {
		mediaType = ""
		switch item.LibraryType {
		case models.LocalMediaLibraryTypeShow:
			mediaType = "episode"
		case models.LocalMediaLibraryTypeMovie:
			mediaType = "movie"
		}
	}
	if mediaType == "series" && (item.LibraryType == models.LocalMediaLibraryTypeShow || item.SeasonNumber > 0 || item.EpisodeNumber > 0) {
		mediaType = "episode"
	}
	if mediaType != "" {
		query.Set("mediaType", mediaType)
	}

	streamItemID := strings.TrimSpace(titleID)
	if mediaType == "episode" && streamItemID != "" && item.SeasonNumber > 0 && item.EpisodeNumber > 0 {
		streamItemID = streamItemID + ":" + formatSeasonEpisode(item.SeasonNumber, item.EpisodeNumber)
	}
	if streamItemID == "" {
		streamItemID = strings.TrimSpace(item.ID)
	}
	if streamItemID != "" {
		query.Set("itemId", streamItemID)
	}
	if title != "" {
		query.Set("title", title)
	}
	if year > 0 {
		query.Set("year", strconv.Itoa(year))
	}
	if season := item.SeasonNumber; season > 0 {
		query.Set("seasonNumber", strconv.Itoa(season))
	}
	if episode := item.EpisodeNumber; episode > 0 {
		query.Set("episodeNumber", strconv.Itoa(episode))
	}
	if mediaType == "episode" {
		if seriesTitle != "" {
			query.Set("seriesName", seriesTitle)
			query.Set("title", seriesTitle)
		}
		if titleID != "" {
			query.Set("seriesId", titleID)
		}
		if item.EpisodeTitle != "" {
			query.Set("episodeName", item.EpisodeTitle)
		}
	} else if mediaType == "movie" && title != "" {
		query.Set("movieName", title)
	}
	for key, value := range externalIDs {
		if strings.TrimSpace(value) != "" {
			query.Set(key, value)
		}
	}
	if probe.DurationSeconds > 0 {
		query.Set("durationHint", strconv.FormatFloat(probe.DurationSeconds, 'f', -1, 64))
	}

	resp := models.LocalMediaPlaybackResponse{
		ItemID:          item.ID,
		FileName:        item.FileName,
		DisplayName:     displayName,
		TitleID:         titleID,
		Title:           title,
		SeriesTitle:     seriesTitle,
		EpisodeTitle:    item.EpisodeTitle,
		Year:            year,
		DurationSeconds: probe.DurationSeconds,
		PosterURL:       posterURL,
		BackdropURL:     backdropURL,
		EpisodeImage:    episodeImageURL,
		ExternalIDs:     externalIDs,
		StreamPath:      streamPath,
		StreamURL:       "/api/video/stream?" + query.Encode(),
		DirectStream:    true,
		SourceType:      models.MediaSourceLocal,
		SourceName:      "Local",
	}
	if h.transmuxEnabled {
		resp.HLSAvailable = true
		resp.HLSStartURL = "/api/video/hls/start?" + query.Encode()
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *LocalMediaHandler) GetArtwork(w http.ResponseWriter, r *http.Request) {
	if h.remote == nil {
		http.NotFound(w, r)
		return
	}
	if h.access != nil {
		libraryID, err := h.access.LibraryIDForItem(r.Context(), strings.TrimSpace(mux.Vars(r)["itemID"]))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if libraryID == "" || !h.requireLibraryAccess(w, r, libraryID) {
			return
		}
	}
	resp, err := h.remote.OpenArtwork(r.Context(), strings.TrimSpace(mux.Vars(r)["itemID"]), strings.TrimSpace(mux.Vars(r)["kind"]))
	if err != nil {
		http.Error(w, "artwork not found", http.StatusNotFound)
		return
	}
	remotemedia.CopyArtwork(w, resp)
}

// LibraryCopyQuery names a catalog title (and, for a series, an episode) to
// look up in the local libraries.
type LibraryCopyQuery struct {
	MediaType string // movie or series
	TitleID   string
	Title     string
	Year      int
	IMDBID    string
	TMDBID    string
	TVDBID    string
	// Season and Episode name the episode of a series; 0 means any. Absolute
	// is its absolute number (anime), when known.
	Season, Episode, Absolute int
}

// LibraryCopy is a profile's copy of a catalog title in a local library.
type LibraryCopy struct {
	ItemID      string
	StreamPath  string
	Name        string
	LibraryName string
	SizeBytes   int64
	// Version names the file and its state: a replaced file has another one.
	Version string
	// Resolve, set for an NZB file, makes its release streamable: StreamPath
	// alone does not play.
	Resolve func(ctx context.Context) (*models.PlaybackResolution, error)
}

// FindLibraryCopy returns the profile's copy of a catalog title (or episode)
// in a local library, nil when it has none. Libraries the profile may not
// open and titles above a kids profile's rating cap do not count, as in the
// library listings. Plex and Jellyfin libraries are not included: they play
// through their own server. Of several files the largest counts, an NZB
// file only when there is no video file. Without a
// request (a scheduled pre-warm) the profile's own account decides.
func (h *LocalMediaHandler) FindLibraryCopy(r *http.Request, profileID string, q LibraryCopyQuery) (*LibraryCopy, error) {
	if h == nil || h.service == nil {
		return nil, nil
	}
	if strings.TrimSpace(q.TitleID) == "" && strings.TrimSpace(q.Title) == "" && q.IMDBID == "" && q.TMDBID == "" && q.TVDBID == "" {
		return nil, nil // nothing to look up
	}
	query := localmedia.WithTitleIDExternalIDs(models.LocalMediaMatchQuery{MediaType: q.MediaType, TitleID: strings.TrimSpace(q.TitleID), Title: strings.TrimSpace(q.Title), Year: q.Year,
		IMDBID: strings.TrimSpace(q.IMDBID), TMDBID: strings.TrimSpace(q.TMDBID), TVDBID: strings.TrimSpace(q.TVDBID)})
	ctx, accountID, isMaster := context.Background(), "", false
	if r != nil {
		ctx, accountID, isMaster = r.Context(), auth.GetAccountID(r), auth.IsMaster(r)
	} else if h.usersSvc != nil {
		if user, ok := h.usersSvc.Get(profileID); ok {
			accountID = user.AccountID
		}
	}
	copies, err := h.service.FindLibraryCopies(ctx, query, q.Season, q.Episode, q.Absolute)
	if err != nil || len(copies) == 0 {
		return nil, err
	}
	// A master key may act for any profile; others only for their account's.
	if profileID != "" && h.access != nil && !isMaster && (accountID == "" || h.usersSvc == nil || !h.usersSvc.BelongsToAccount(profileID, accountID)) {
		return nil, nil
	}
	movieCap, tvCap := h.profileKidsRatingCaps(profileID)
	best, err := localmedia.PickLibraryCopy(copies, func(c localmedia.LibraryCopy) (bool, error) {
		if h.access != nil {
			if allowed, err := h.access.CanAccess(ctx, c.LibraryID, accountID, profileID, isMaster); err != nil || !allowed {
				return false, err
			}
		}
		if movieCap != "" || tvCap != "" {
			group := models.LocalMediaItemGroup{LibraryType: c.Item.LibraryType}
			if c.Item.Metadata != nil {
				group.Certification = strings.TrimSpace(c.Item.Metadata.Certification)
			}
			return kids.IsLibraryGroupAllowed(group, movieCap, tvCap), nil
		}
		return true, nil
	})
	if err != nil || best == nil {
		return nil, err
	}
	name := strings.TrimSpace(best.Item.FileName)
	if name == "" {
		name = filepath.Base(best.Item.FilePath)
	}
	found := &LibraryCopy{ItemID: best.Item.ID, StreamPath: localmedia.BuildStreamPath(best.Item), Name: name, LibraryName: best.LibraryName, SizeBytes: best.Item.SizeBytes}
	found.Version = libraryCopyVersion(best.Item)
	if localmedia.IsNZBFile(best.Item.FilePath) {
		itemID := best.Item.ID
		found.Resolve = func(ctx context.Context) (*models.PlaybackResolution, error) {
			item, err := h.service.GetItem(ctx, itemID) // checks that it is still in its library
			if err != nil {
				return nil, err
			}
			return h.resolveNZBItem(ctx, profileID, *item, q)
		}
	}
	return found, nil
}
