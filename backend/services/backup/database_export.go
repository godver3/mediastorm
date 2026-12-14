package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"novastream/models"
)

// databaseExportSections lists durable database sections expected in modern backups.
// Used by tests to prevent silent coverage regressions.
var databaseExportSections = []string{
	"accounts",
	"users",
	"sessions",
	"invitations",
	"remoteAccessInvites",
	"remoteAccessPairings",
	"shareLinks",
	"clients",
	"clientSettings",
	"userSettings",
	"watchlist",
	"watchlistTombstones",
	"hiddenItems",
	"watchHistory",
	"playbackProgress",
	"contentPreferences",
	"seriesOrdering",
	"customLists",
	"notificationChannels",
	"notificationObservations",
	"localMediaLibraries",
	"localMediaItems",
	"remoteMediaLibraries",
	"remoteMediaItems",
	"libraryAccessPolicies",
	"recordingRules",
	"recordings",
	"numbersStationProgress",
	"qualityPresets",
	"titleQualityPresets",
	"sportsTeams",
	"sportsTeamChannelLinks",
}

// exportDatabaseBytes queries durable tables and returns the export as JSON bytes.
func (s *Service) exportDatabaseBytes() ([]byte, error) {
	ctx := context.Background()
	export := databaseExport{
		Version:    "2.1",
		ExportedAt: time.Now().UTC(),
	}

	accounts, err := s.store.Accounts().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export accounts: %w", err)
	}
	export.Accounts = make([]models.AccountStorage, 0, len(accounts))
	for _, a := range accounts {
		export.Accounts = append(export.Accounts, a.ToStorage())
	}

	numbersStationProgress, err := s.store.NumbersStation().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export numbers station progress: %w", err)
	}
	export.NumbersStationProgress = numbersStationProgress

	users, err := s.store.Users().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export users: %w", err)
	}
	export.Users = make([]rawUser, len(users))
	for i, u := range users {
		export.Users[i] = rawUser(u)
	}

	sessions, err := s.store.Sessions().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export sessions: %w", err)
	}
	export.Sessions = sessions

	invitations, err := s.store.Invitations().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export invitations: %w", err)
	}
	export.Invitations = invitations

	remoteInvites, err := s.store.RemoteAccessInvites().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export remote access invites: %w", err)
	}
	export.RemoteAccessInvites = make([]rawRemoteAccessInvite, 0, len(remoteInvites))
	for _, inv := range remoteInvites {
		export.RemoteAccessInvites = append(export.RemoteAccessInvites, rawRemoteAccessInvite{
			ID: inv.ID, TokenHash: inv.TokenHash, ConnectionCode: inv.ConnectionCode,
			IrohInvite: inv.IrohInvite, CreatedBy: inv.CreatedBy, PeerName: inv.PeerName,
			ExpiresAt: inv.ExpiresAt, UsedAt: inv.UsedAt, UsedByPeerID: inv.UsedByPeerID,
			RevokedAt: inv.RevokedAt, CreatedAt: inv.CreatedAt,
		})
	}
	remotePairings, err := s.store.RemoteAccessPairings().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export remote access pairings: %w", err)
	}
	export.RemoteAccessPairings = make([]rawRemoteAccessPairing, 0, len(remotePairings))
	for _, pairing := range remotePairings {
		export.RemoteAccessPairings = append(export.RemoteAccessPairings, rawRemoteAccessPairing{
			ID: pairing.ID, InviteID: pairing.InviteID, PeerID: pairing.PeerID,
			CredentialHash: pairing.CredentialHash, PeerName: pairing.PeerName, CreatedBy: pairing.CreatedBy,
			CreatedAt: pairing.CreatedAt, LastAuthenticatedAt: pairing.LastAuthenticatedAt, RevokedAt: pairing.RevokedAt,
		})
	}

	shareLinks, err := s.store.ShareLinks().ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("export share links: %w", err)
	}
	export.ShareLinks = make([]rawShareLink, 0, len(shareLinks))
	for _, link := range shareLinks {
		params := link.Params
		if params == nil {
			params = map[string]string{}
		}
		export.ShareLinks = append(export.ShareLinks, rawShareLink{
			Token: link.Token, AccountID: link.AccountID, IsMaster: link.IsMaster,
			Label: link.Label, Params: params, MaxUses: link.MaxUses, UseCount: link.UseCount,
			Active: link.Active, CreatedAt: link.CreatedAt, ExpiresAt: link.ExpiresAt,
			LastUsedAt: link.LastUsedAt,
		})
	}

	clients, err := s.store.Clients().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export clients: %w", err)
	}
	export.Clients = clients

	clientSettings, err := s.store.ClientSettings().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export client settings: %w", err)
	}
	export.ClientSettings = clientSettings

	userSettings, err := s.store.UserSettings().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export user settings: %w", err)
	}
	export.UserSettings = userSettings

	watchlist, err := s.store.Watchlist().ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("export watchlist: %w", err)
	}
	export.Watchlist = watchlist

	tombstones, err := s.store.Watchlist().ListTombstonesAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("export watchlist tombstones: %w", err)
	}
	export.WatchlistTombstones = tombstones

	hiddenItems, err := s.store.HiddenItems().ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("export hidden items: %w", err)
	}
	export.HiddenItems = hiddenItems

	watchHistory, err := s.store.WatchHistory().ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("export watch history: %w", err)
	}
	export.WatchHistory = watchHistory

	playbackProgress, err := s.store.PlaybackProgress().ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("export playback progress: %w", err)
	}
	export.PlaybackProgress = playbackProgress

	seriesOrdering, err := s.store.SeriesOrdering().ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("export series ordering: %w", err)
	}
	export.SeriesOrdering = seriesOrdering

	notificationChannels, err := s.store.Notifications().ListAllChannels(ctx)
	if err != nil {
		return nil, fmt.Errorf("export notification channels: %w", err)
	}
	export.NotificationChannels = notificationChannels

	notificationObservations, err := s.store.Notifications().ListAllObservations(ctx)
	if err != nil {
		return nil, fmt.Errorf("export notification observations: %w", err)
	}
	export.NotificationObservations = notificationObservations

	localLibraries, err := s.store.LocalMedia().ListLibraries(ctx)
	if err != nil {
		return nil, fmt.Errorf("export local media libraries: %w", err)
	}
	export.LocalMediaLibraries = localLibraries
	export.LocalMediaItems = make([]localMediaItemExport, 0)
	for _, library := range localLibraries {
		items, err := s.store.LocalMedia().ListAllItemsByLibrary(ctx, library.ID)
		if err != nil {
			return nil, fmt.Errorf("export local media items for %s: %w", library.ID, err)
		}
		for _, item := range items {
			export.LocalMediaItems = append(export.LocalMediaItems, localMediaItemExport{
				ID: item.ID, LibraryID: item.LibraryID, RelativePath: item.RelativePath,
				FilePath: item.FilePath, FileName: item.FileName, LibraryType: item.LibraryType,
				DetectedTitle: item.DetectedTitle, DetectedYear: item.DetectedYear,
				SeasonNumber: item.SeasonNumber, EpisodeNumber: item.EpisodeNumber,
				Confidence: item.Confidence, MatchStatus: item.MatchStatus,
				MatchedTitleID: item.MatchedTitleID, MatchedMediaType: item.MatchedMediaType,
				MatchedName: item.MatchedName, MatchedYear: item.MatchedYear,
				IsMissing: item.IsMissing, MissingSince: item.MissingSince,
				Metadata: item.Metadata, Probe: item.Probe, SizeBytes: item.SizeBytes,
				ModifiedAt: item.ModifiedAt, LastScannedAt: item.LastScannedAt,
				LastSeenScanID: item.LastSeenScanID, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
			})
		}
	}

	remoteLibraries, err := s.store.RemoteMedia().ListLibraries(ctx)
	if err != nil {
		return nil, fmt.Errorf("export remote media libraries: %w", err)
	}
	export.RemoteMediaLibraries = remoteLibraries
	export.RemoteMediaItems = make([]models.RemoteMediaItem, 0)
	for _, library := range remoteLibraries {
		items, err := s.store.RemoteMedia().ListItems(ctx, library.ID, true)
		if err != nil {
			return nil, fmt.Errorf("export remote media items for %s: %w", library.ID, err)
		}
		export.RemoteMediaItems = append(export.RemoteMediaItems, items...)
	}

	libraryAccess, err := s.store.LibraryAccess().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("export library access policies: %w", err)
	}
	export.LibraryAccessPolicies = libraryAccess

	recordingRules, err := s.store.RecordingRules().ListRules(ctx, "", true, false)
	if err != nil {
		return nil, fmt.Errorf("export recording rules: %w", err)
	}
	export.RecordingRules = recordingRules

	recordings, err := s.store.Recordings().List(ctx, models.RecordingListFilter{IncludeAll: true})
	if err != nil {
		return nil, fmt.Errorf("export recordings: %w", err)
	}
	export.Recordings = recordings

	presets, err := s.store.QualityPresets().ListPresets(ctx)
	if err != nil {
		return nil, fmt.Errorf("export quality presets: %w", err)
	}
	export.QualityPresets = presets

	titlePresets, err := s.store.QualityPresets().ListTitlePresets(ctx)
	if err != nil {
		return nil, fmt.Errorf("export title quality presets: %w", err)
	}
	export.TitleQualityPresets = nonNilSlice(titlePresets)

	sportsTeams, err := s.store.SportsLinks().ListAllTeams(ctx)
	if err != nil {
		return nil, fmt.Errorf("export sports teams: %w", err)
	}
	export.SportsTeams = nonNilSlice(sportsTeams)

	sportsLinks, err := s.store.SportsLinks().ListAllLinks(ctx)
	if err != nil {
		return nil, fmt.Errorf("export sports team channel links: %w", err)
	}
	export.SportsTeamChannelLinks = nonNilSlice(sportsLinks)

	export.ContentPreferences = make(map[string][]models.ContentPreference)
	export.CustomLists = make(map[string][]customListExport)
	for _, u := range users {
		prefs, err := s.store.ContentPreferences().ListByUser(ctx, u.ID)
		if err != nil {
			return nil, fmt.Errorf("export content preferences for %s: %w", u.ID, err)
		}
		if len(prefs) > 0 {
			export.ContentPreferences[u.ID] = prefs
		}

		lists, err := s.store.CustomLists().ListByUser(ctx, u.ID)
		if err != nil {
			return nil, fmt.Errorf("export custom lists for %s: %w", u.ID, err)
		}
		for _, list := range lists {
			items, err := s.store.CustomLists().GetItems(ctx, list.ID)
			if err != nil {
				return nil, fmt.Errorf("export custom list %s items: %w", list.ID, err)
			}
			export.CustomLists[u.ID] = append(export.CustomLists[u.ID], customListExport{
				List:  list,
				Items: items,
			})
		}
	}

	return json.MarshalIndent(export, "", "  ")
}
