package remotemedia

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"novastream/config"
	"novastream/internal/datastore"
	"novastream/models"
	"novastream/services/jellyfin"
	"novastream/services/plex"
)

var ErrNotFound = errors.New("remote media not found")

type AvailableLibrary struct {
	ID         string                       `json:"id"`
	Name       string                       `json:"name"`
	Type       models.LocalMediaLibraryType `json:"type"`
	ServerID   string                       `json:"serverId,omitempty"`
	ServerName string                       `json:"serverName,omitempty"`
}

func localLibraryType(providerType string) models.LocalMediaLibraryType {
	switch strings.ToLower(strings.TrimSpace(providerType)) {
	case "movie", "movies":
		return models.LocalMediaLibraryTypeMovie
	case "show", "tvshows":
		return models.LocalMediaLibraryTypeShow
	default:
		return models.LocalMediaLibraryTypeOther
	}
}

type AvailableServer struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Platform    string                `json:"platform,omitempty"`
	Online      bool                  `json:"online"`
	Connections []plex.PlexConnection `json:"connections"`
}

type VerifiedServer struct {
	ServerID   string             `json:"serverId"`
	ServerName string             `json:"serverName"`
	ServerURL  string             `json:"serverUrl"`
	Libraries  []AvailableLibrary `json:"libraries"`
}

// ErrSyncInProgress reports that the library is already being synced.
var ErrSyncInProgress = errors.New("library sync already in progress")

type Service struct {
	syncing  sync.Map // library IDs being synced
	repo     datastore.RemoteMediaRepository
	cfg      *config.Manager
	plex     *plex.Client
	jellyfin *jellyfin.Client
	servers  plexServerResolver
}

const plexServerCacheTTL = 5 * time.Minute

type plexServerCacheEntry struct {
	server    plex.PlexResource
	authToken string
	expiresAt time.Time
}

// plexServerResolver prevents artwork and playback requests from each fetching
// the Plex resource list independently. Keeping the load under the mutex also
// collapses a burst of poster requests into one plex.tv request.
type plexServerResolver struct {
	mu      sync.Mutex
	entries map[string]plexServerCacheEntry
	now     func() time.Time
}

func (r *plexServerResolver) resolve(accountID, authToken, serverID string, load func(string) ([]plex.PlexResource, error)) (plex.PlexResource, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	key := accountID + "\x00" + serverID
	if cached, ok := r.entries[key]; ok && cached.authToken == authToken && now.Before(cached.expiresAt) {
		return cached.server, nil
	}

	servers, err := load(authToken)
	if err != nil {
		return plex.PlexResource{}, err
	}
	if r.entries == nil {
		r.entries = make(map[string]plexServerCacheEntry)
	}
	// A refreshed resource list may no longer grant access to this server.
	// Never reuse its previous access token when the server is absent.
	delete(r.entries, key)
	for _, server := range servers {
		serverKey := accountID + "\x00" + server.ClientIdentifier
		r.entries[serverKey] = plexServerCacheEntry{
			server:    server,
			authToken: authToken,
			expiresAt: now.Add(plexServerCacheTTL),
		}
	}
	if cached, ok := r.entries[key]; ok {
		return cached.server, nil
	}
	return plex.PlexResource{}, errors.New("Plex server unavailable")
}

func NewService(store *datastore.DataStore, cfg *config.Manager, plexClient *plex.Client, jellyfinClient *jellyfin.Client) (*Service, error) {
	if store == nil || cfg == nil {
		return nil, errors.New("remote media datastore and config are required")
	}
	return &Service{repo: store.RemoteMedia(), cfg: cfg, plex: plexClient, jellyfin: jellyfinClient}, nil
}

func (s *Service) ListLibraries(ctx context.Context) ([]models.RemoteMediaLibrary, error) {
	return s.repo.ListLibraries(ctx)
}
func (s *Service) GetLibrary(ctx context.Context, id string) (*models.RemoteMediaLibrary, error) {
	return s.repo.GetLibrary(ctx, id)
}
func (s *Service) GetItem(ctx context.Context, id string) (*models.RemoteMediaItem, error) {
	return s.repo.GetItem(ctx, id)
}

func (s *Service) DiscoverPlexServers(accountID string) ([]AvailableServer, error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, err
	}
	account := settings.Plex.GetAccountByID(accountID)
	if account == nil || account.AuthToken == "" {
		return nil, errors.New("Plex account not connected")
	}
	servers, err := s.plex.GetVisibleServers(account.AuthToken)
	if err != nil {
		return nil, err
	}
	result := make([]AvailableServer, 0, len(servers))
	for _, server := range servers {
		connections := make([]plex.PlexConnection, 0, len(server.Connections))
		for _, connection := range server.Connections {
			if _, err := plex.NormalizeServerURL(connection.URI); err == nil {
				connections = append(connections, connection)
			}
		}
		result = append(result, AvailableServer{
			ID:          server.ClientIdentifier,
			Name:        server.Name,
			Platform:    server.Platform,
			Online:      server.Presence,
			Connections: connections,
		})
	}
	return result, nil
}

func (s *Service) VerifyPlexServer(ctx context.Context, accountID, serverID, serverURL string) (*VerifiedServer, error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, err
	}
	account := settings.Plex.GetAccountByID(accountID)
	if account == nil || account.AuthToken == "" {
		return nil, errors.New("Plex account not connected")
	}
	server, err := s.servers.resolve(accountID, account.AuthToken, strings.TrimSpace(serverID), s.plex.GetVisibleServers)
	if err != nil {
		return nil, err
	}
	normalizedURL, err := plex.NormalizeServerURL(serverURL)
	if err != nil {
		return nil, err
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	libraries, err := s.plex.GetServerLibrariesAt(verifyCtx, server, normalizedURL)
	if err != nil {
		return nil, fmt.Errorf("connect to Plex server %q at %s: %w", server.Name, normalizedURL, err)
	}
	available := make([]AvailableLibrary, 0, len(libraries))
	for _, library := range libraries {
		available = append(available, AvailableLibrary{
			ID:         library.Key,
			Name:       library.Title,
			Type:       localLibraryType(library.Type),
			ServerID:   server.ClientIdentifier,
			ServerName: server.Name,
		})
	}
	return &VerifiedServer{
		ServerID:   server.ClientIdentifier,
		ServerName: server.Name,
		ServerURL:  normalizedURL,
		Libraries:  available,
	}, nil
}

func (s *Service) plexServerForLibrary(library *models.RemoteMediaLibrary, authToken string) (plex.PlexResource, error) {
	load := s.plex.GetAccessibleServers
	if strings.TrimSpace(library.ServerURL) != "" {
		load = s.plex.GetVisibleServers
	}
	server, err := s.servers.resolve(library.AccountID, authToken, library.ServerID, load)
	if err != nil {
		return plex.PlexResource{}, err
	}
	if strings.TrimSpace(library.ServerURL) == "" {
		return server, nil
	}
	return plex.WithConnection(server, library.ServerURL)
}

func (s *Service) Discover(ctx context.Context, provider, accountID string) ([]AvailableLibrary, error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case models.MediaSourceJellyfin:
		account := settings.Jellyfin.GetAccountByID(accountID)
		if account == nil || account.Token == "" {
			return nil, errors.New("Jellyfin account not connected")
		}
		libraries, err := s.jellyfin.GetLibraries(account.ServerURL, account.Token, account.UserID)
		if err != nil {
			return nil, err
		}
		result := make([]AvailableLibrary, 0, len(libraries))
		for _, library := range libraries {
			result = append(result, AvailableLibrary{ID: library.ID, Name: library.Name, Type: localLibraryType(library.CollectionType), ServerName: account.Name})
		}
		return result, nil
	case models.MediaSourcePlex:
		account := settings.Plex.GetAccountByID(accountID)
		if account == nil || account.AuthToken == "" {
			return nil, errors.New("Plex account not connected")
		}
		servers, err := s.plex.GetAccessibleServers(account.AuthToken)
		if err != nil {
			return nil, err
		}
		result := []AvailableLibrary{}
		for _, server := range servers {
			libraries, err := s.plex.GetServerLibraries(server)
			if err != nil {
				continue
			}
			for _, library := range libraries {
				result = append(result, AvailableLibrary{ID: library.Key, Name: library.Title, Type: localLibraryType(library.Type), ServerID: server.ClientIdentifier, ServerName: server.Name})
			}
		}
		return result, nil
	default:
		return nil, errors.New("provider must be plex or jellyfin")
	}
}

func (s *Service) CreateLibrary(ctx context.Context, input models.RemoteMediaLibraryCreateInput) (*models.RemoteMediaLibrary, error) {
	provider := strings.ToLower(strings.TrimSpace(input.Provider))
	if provider != models.MediaSourcePlex && provider != models.MediaSourceJellyfin {
		return nil, errors.New("invalid remote provider")
	}
	if input.AccountID == "" || input.ExternalLibraryID == "" {
		return nil, errors.New("accountId and externalLibraryId are required")
	}
	existing, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	for i := range existing {
		library := &existing[i]
		if library.Provider == provider && library.AccountID == input.AccountID && library.ServerID == input.ServerID && library.ExternalLibraryID == input.ExternalLibraryID {
			updated := false
			if name := strings.TrimSpace(input.Name); name != "" && name != library.Name {
				library.Name = name
				updated = true
			}
			if provider == models.MediaSourcePlex && input.ServerURL != "" && input.ServerURL != library.ServerURL {
				normalized, err := plex.NormalizeServerURL(input.ServerURL)
				if err != nil {
					return nil, err
				}
				library.ServerURL = normalized
				updated = true
			}
			if updated {
				library.UpdatedAt = time.Now().UTC()
				if err := s.repo.UpdateLibrary(ctx, library); err != nil {
					return nil, err
				}
			}
			if _, err := s.Sync(ctx, library.ID); err != nil {
				return s.repo.GetLibrary(ctx, library.ID)
			}
			return s.repo.GetLibrary(ctx, library.ID)
		}
	}
	now := time.Now().UTC()
	serverURL := strings.TrimSpace(input.ServerURL)
	if provider == models.MediaSourcePlex && serverURL != "" {
		serverURL, err = plex.NormalizeServerURL(serverURL)
		if err != nil {
			return nil, err
		}
	}
	library := &models.RemoteMediaLibrary{ID: uuid.NewString(), Name: strings.TrimSpace(input.Name), Type: input.Type,
		Provider: provider, AccountID: input.AccountID, ServerID: input.ServerID, ServerName: input.ServerName, ServerURL: serverURL,
		ExternalLibraryID: input.ExternalLibraryID, CreatedAt: now, UpdatedAt: now, LastSyncStatus: models.LocalMediaScanStatusIdle}
	if library.Name == "" {
		library.Name = "Remote Library"
	}
	if library.Type == "" {
		library.Type = models.LocalMediaLibraryTypeMovie
	}
	if err := s.repo.CreateLibrary(ctx, library); err != nil {
		return nil, err
	}
	if _, err := s.Sync(ctx, library.ID); err != nil {
		// Keep the configuration and its failed status so the admin page can show
		// the provider error and offer Sync retry without requiring re-entry.
		return s.repo.GetLibrary(ctx, library.ID)
	}
	return s.repo.GetLibrary(ctx, library.ID)
}

func (s *Service) DeleteLibrary(ctx context.Context, id string) error {
	return s.repo.DeleteLibrary(ctx, id)
}

func (s *Service) Sync(ctx context.Context, id string) (int, error) {
	// Overlapping syncs of one library would mark each other's items missing.
	if _, running := s.syncing.LoadOrStore(id, struct{}{}); running {
		return 0, ErrSyncInProgress
	}
	defer s.syncing.Delete(id)
	library, err := s.repo.GetLibrary(ctx, id)
	if err != nil || library == nil {
		if err == nil {
			err = ErrNotFound
		}
		return 0, err
	}
	now := time.Now().UTC()
	library.LastSyncStartedAt = &now
	library.LastSyncStatus = models.LocalMediaScanStatusScanning
	library.LastSyncError = ""
	library.UpdatedAt = now
	if err := s.repo.UpdateLibrary(ctx, library); err != nil {
		return 0, err
	}
	items, syncErr := s.fetch(ctx, library)
	if syncErr == nil {
		syncID := uuid.NewString()
		for i := range items {
			items[i].LastSeenSyncID = syncID
			items[i].LibraryID = library.ID
			if err := s.repo.UpsertItem(ctx, &items[i]); err != nil {
				syncErr = err
				break
			}
		}
		if syncErr == nil {
			syncErr = s.repo.MarkItemsMissingNotSeenInSync(ctx, library.ID, syncID)
		}
	}
	finished := time.Now().UTC()
	library.LastSyncFinishedAt = &finished
	library.UpdatedAt = finished
	if syncErr != nil {
		library.LastSyncStatus = models.LocalMediaScanStatusFailed
		library.LastSyncError = syncErr.Error()
	} else {
		library.LastSyncStatus = models.LocalMediaScanStatusComplete
		library.LastSyncTotal = len(items)
	}
	_ = s.repo.UpdateLibrary(ctx, library)
	return len(items), syncErr
}

func (s *Service) fetch(ctx context.Context, library *models.RemoteMediaLibrary) ([]models.RemoteMediaItem, error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return nil, err
	}
	if library.Provider == models.MediaSourceJellyfin {
		account := settings.Jellyfin.GetAccountByID(library.AccountID)
		if account == nil {
			return nil, errors.New("Jellyfin account missing")
		}
		collectionType := ""
		switch library.Type {
		case models.LocalMediaLibraryTypeMovie:
			collectionType = "movies"
		case models.LocalMediaLibraryTypeShow:
			collectionType = "tvshows"
		}
		items, err := s.jellyfin.GetLibraryItems(account.ServerURL, account.Token, account.UserID, library.ExternalLibraryID, collectionType)
		if err != nil {
			return nil, err
		}
		return normalizeJellyfin(library, items), nil
	}
	account := settings.Plex.GetAccountByID(library.AccountID)
	if account == nil {
		return nil, errors.New("Plex account missing")
	}
	server, err := s.plexServerForLibrary(library, account.AuthToken)
	if err != nil {
		return nil, err
	}
	items, err := s.plex.GetServerLibraryItems(server, library.ExternalLibraryID, string(library.Type))
	if err != nil {
		return nil, err
	}
	return normalizePlex(library, items), nil
}
