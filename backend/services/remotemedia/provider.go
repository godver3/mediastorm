package remotemedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/plex"
	"novastream/services/streaming"
)

func (s *Service) Playback(ctx context.Context, itemID string) (*models.LocalMediaPlaybackResponse, error) {
	item, err := s.repo.GetItem(ctx, itemID)
	if err != nil || item == nil {
		return nil, ErrNotFound
	}
	library, err := s.repo.GetLibrary(ctx, item.LibraryID)
	if err != nil || library == nil {
		return nil, ErrNotFound
	}
	mediaType := "movie"
	if item.LibraryType == models.LocalMediaLibraryTypeShow {
		mediaType = "episode"
	}
	seriesTitle := ""
	if mediaType == "episode" {
		seriesTitle = item.Title
	}
	// Only expose a titleId when the item has real catalog external IDs.
	// Plex/Jellyfin group keys are library-local and collide with TVDB/TMDB
	// numeric IDs (e.g. home-video rating key 264995 → wrong movie metadata).
	titleID := remoteCatalogTitleID(item)
	values := url.Values{
		"path":              {item.StreamPath},
		"transmux":          {"0"},
		"mediaType":         {mediaType},
		"sourceServiceType": {library.Provider},
	}
	streamItemID := titleID
	if mediaType == "episode" && streamItemID != "" && item.SeasonNumber > 0 && item.EpisodeNumber > 0 {
		streamItemID += fmt.Sprintf(":S%02dE%02d", item.SeasonNumber, item.EpisodeNumber)
	}
	if streamItemID == "" {
		streamItemID = item.ID
	}
	values.Set("itemId", streamItemID)
	if titleID != "" {
		values.Set("titleId", titleID)
	}
	if item.Title != "" {
		values.Set("title", item.Title)
	}
	if item.Year > 0 {
		values.Set("year", strconv.Itoa(item.Year))
	}
	if mediaType == "episode" {
		values.Set("seriesName", item.Title)
		if titleID != "" {
			values.Set("seriesId", titleID)
		}
		if item.EpisodeTitle != "" {
			values.Set("episodeName", item.EpisodeTitle)
		}
		if item.SeasonNumber > 0 {
			values.Set("seasonNumber", strconv.Itoa(item.SeasonNumber))
		}
		if item.EpisodeNumber > 0 {
			values.Set("episodeNumber", strconv.Itoa(item.EpisodeNumber))
		}
	} else if item.Title != "" {
		values.Set("movieName", item.Title)
	}
	for key, value := range externalMap(item.ExternalIDs) {
		if strings.TrimSpace(value) != "" {
			values.Set(key, value)
		}
	}
	return &models.LocalMediaPlaybackResponse{ItemID: item.ID, FileName: item.FileName, DisplayName: item.Title, TitleID: titleID, Title: item.Title, SeriesTitle: seriesTitle, EpisodeTitle: item.EpisodeTitle, Year: item.Year, DurationSeconds: item.DurationSeconds, ExternalIDs: externalMap(item.ExternalIDs), StreamPath: item.StreamPath, StreamURL: "/api/video/stream?" + values.Encode(), DirectStream: true, SourceType: library.Provider, SourceName: strings.Title(library.Provider)}, nil
}

// remoteCatalogTitleID returns a provider-prefixed catalog title id when the
// remote item has IMDB/TMDB/TVDB tags. Untagged library media returns empty so
// clients key progress by stream path instead of a bare library rating key.
func remoteCatalogTitleID(item *models.RemoteMediaItem) string {
	if item == nil {
		return ""
	}
	ids := item.ExternalIDs
	if ids == nil {
		return ""
	}
	imdb := strings.TrimSpace(ids.IMDB)
	tmdb := strings.TrimSpace(ids.TMDB)
	tvdb := strings.TrimSpace(ids.TVDB)
	if imdb == "" && tmdb == "" && tvdb == "" {
		return ""
	}
	isShow := item.LibraryType == models.LocalMediaLibraryTypeShow
	if tmdb != "" {
		if isShow {
			return "tmdb:tv:" + tmdb
		}
		return "tmdb:movie:" + tmdb
	}
	if tvdb != "" {
		if isShow {
			return "tvdb:series:" + tvdb
		}
		return "tvdb:movie:" + tvdb
	}
	return imdb
}

func externalMap(ids *models.LocalMediaExternalIDs) map[string]string {
	m := map[string]string{}
	if ids != nil {
		if ids.IMDB != "" {
			m["imdb"] = ids.IMDB
		}
		if ids.TMDB != "" {
			m["tmdb"] = ids.TMDB
		}
		if ids.TVDB != "" {
			m["tvdb"] = ids.TVDB
		}
	}
	return m
}

type Provider struct{ service *Service }

func NewProvider(service *Service) *Provider { return &Provider{service: service} }

func (p *Provider) GetDuration(ctx context.Context, path string) (float64, error) {
	if p == nil || p.service == nil {
		return 0, streaming.ErrNotFound
	}
	prefix := ""
	if strings.HasPrefix(path, "plexmedia:") {
		prefix = "plexmedia:"
	} else if strings.HasPrefix(path, "jellyfinmedia:") {
		prefix = "jellyfinmedia:"
	} else {
		return 0, streaming.ErrNotFound
	}
	id := strings.TrimSpace(strings.TrimPrefix(path, prefix))
	if slash := strings.IndexByte(id, '/'); slash >= 0 {
		id = id[:slash]
	}
	item, err := p.service.repo.GetItem(ctx, id)
	if err != nil || item == nil || item.DurationSeconds <= 0 {
		return 0, streaming.ErrNotFound
	}
	return item.DurationSeconds, nil
}

func (p *Provider) Stream(ctx context.Context, req streaming.Request) (*streaming.Response, error) {
	prefix := ""
	provider := ""
	if strings.HasPrefix(req.Path, "plexmedia:") {
		prefix = "plexmedia:"
		provider = models.MediaSourcePlex
	} else if strings.HasPrefix(req.Path, "jellyfinmedia:") {
		prefix = "jellyfinmedia:"
		provider = models.MediaSourceJellyfin
	} else {
		return nil, streaming.ErrNotFound
	}
	id := strings.TrimSpace(strings.TrimPrefix(req.Path, prefix))
	if slash := strings.IndexByte(id, '/'); slash >= 0 {
		id = id[:slash]
	}
	item, err := p.service.repo.GetItem(ctx, id)
	if err != nil || item == nil {
		return nil, streaming.ErrNotFound
	}
	library, err := p.service.repo.GetLibrary(ctx, item.LibraryID)
	if err != nil || library == nil || library.Provider != provider {
		return nil, streaming.ErrNotFound
	}
	resp, err := p.service.openStream(ctx, library, item, req.Method, req.RangeHeader)
	if err != nil {
		return nil, err
	}
	headers := make(http.Header)
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Content-Disposition"} {
		if value := resp.Header.Get(key); value != "" {
			headers.Set(key, value)
		}
	}
	length, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	return &streaming.Response{Body: resp.Body, Headers: headers, Status: resp.StatusCode, ContentLength: length, Filename: item.FileName}, nil
}

func (s *Service) openStream(ctx context.Context, library *models.RemoteMediaLibrary, item *models.RemoteMediaItem, method, rangeHeader string) (*http.Response, error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, err
	}
	if method == "" {
		method = http.MethodGet
	}
	if library.Provider == models.MediaSourceJellyfin {
		account := settings.Jellyfin.GetAccountByID(library.AccountID)
		if account == nil {
			return nil, ErrNotFound
		}
		return s.jellyfin.OpenStream(ctx, account.ServerURL, account.Token, item.ExternalItemID, item.ExternalMediaID, method, rangeHeader)
	}
	account := settings.Plex.GetAccountByID(library.AccountID)
	if account == nil {
		return nil, ErrNotFound
	}
	server, err := s.plexServerForLibrary(library, account.AuthToken)
	if err != nil {
		return nil, err
	}
	partKey := ""
	if item.ProviderData != nil {
		partKey = strings.TrimSpace(item.ProviderData["partKey"])
	}
	if partKey == "" {
		// Backup restore used to drop providerData (json:"-"); repair on demand from Plex.
		repaired, repairErr := s.repairPlexPartKey(ctx, library, item, server)
		if repairErr != nil {
			return nil, fmt.Errorf("Plex item %s missing partKey: %w (re-sync the remote library)", item.ID, repairErr)
		}
		partKey = repaired
	}
	return s.plex.OpenServerPath(ctx, server, partKey, method, rangeHeader)
}

// repairPlexPartKey re-fetches Plex metadata for a single item and persists partKey
// (and poster/backdrop paths) when they were lost (e.g. backup restore without providerData).
func (s *Service) repairPlexPartKey(ctx context.Context, library *models.RemoteMediaLibrary, item *models.RemoteMediaItem, server plex.PlexResource) (string, error) {
	if s == nil || s.plex == nil || item == nil {
		return "", errors.New("unavailable")
	}
	ratingKey := strings.TrimSpace(item.ExternalItemID)
	if ratingKey == "" {
		return "", errors.New("item has no external rating key")
	}
	meta, err := s.plex.GetServerMetadata(ctx, server, ratingKey)
	if err != nil {
		return "", err
	}
	normalized := normalizePlex(library, []plex.PlexLibraryItem{*meta})
	var match *models.RemoteMediaItem
	for i := range normalized {
		if normalized[i].ExternalMediaID == item.ExternalMediaID ||
			normalized[i].ID == item.ID ||
			(item.ExternalMediaID == "" && len(normalized) == 1) {
			match = &normalized[i]
			break
		}
	}
	if match == nil && len(normalized) > 0 {
		// Fall back to first part when media ID is missing from stored row.
		match = &normalized[0]
	}
	if match == nil {
		return "", errors.New("item not found during repair")
	}
	partKey := strings.TrimSpace(match.ProviderData["partKey"])
	if partKey == "" {
		return "", errors.New("Plex metadata has empty part key")
	}
	if item.ProviderData == nil {
		item.ProviderData = map[string]string{}
	}
	for k, v := range match.ProviderData {
		item.ProviderData[k] = v
	}
	item.LibraryID = library.ID
	item.UpdatedAt = time.Now().UTC()
	if err := s.repo.UpsertItem(ctx, item); err != nil {
		log.Printf("[remotemedia] failed to persist repaired partKey for %s: %v", item.ID, err)
		// Still return the key so this request can stream.
	} else {
		log.Printf("[remotemedia] repaired partKey for plex item %s", item.ID)
	}
	return partKey, nil
}

func (s *Service) OpenArtwork(ctx context.Context, itemID, kind string) (*http.Response, error) {
	item, err := s.repo.GetItem(ctx, itemID)
	if err != nil || item == nil {
		return nil, ErrNotFound
	}
	library, err := s.repo.GetLibrary(ctx, item.LibraryID)
	if err != nil || library == nil {
		return nil, ErrNotFound
	}
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, err
	}
	if library.Provider == models.MediaSourceJellyfin {
		account := settings.Jellyfin.GetAccountByID(library.AccountID)
		if account == nil {
			return nil, ErrNotFound
		}
		target := item.ExternalItemID
		if item.LibraryType == models.LocalMediaLibraryTypeShow && item.GroupKey != "" {
			target = item.GroupKey
		}
		imageKind := "Primary"
		if kind == "backdrop" {
			imageKind = "Backdrop"
		}
		return s.jellyfin.OpenImage(ctx, account.ServerURL, account.Token, target, imageKind)
	}
	account := settings.Plex.GetAccountByID(library.AccountID)
	if account == nil {
		return nil, ErrNotFound
	}
	path := item.ProviderData["posterPath"]
	if kind == "backdrop" {
		path = item.ProviderData["backdropPath"]
	}
	server, err := s.plexServerForLibrary(library, account.AuthToken)
	if err != nil {
		return nil, err
	}
	return s.plex.OpenServerPath(ctx, server, path, http.MethodGet, "")
}

func CopyArtwork(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
