package backup

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"

	"novastream/internal/datastore"
	"novastream/models"
)

// restoredRecording is a backed-up recording as it is restored, given the
// rules the restore created.
func restoredRecording(recording models.Recording, restoredRules map[string]bool) models.Recording {
	if recording.KeepGroup == "" && recording.RuleID != "" {
		// Backups from before retention: the group is the rule, and the
		// keep that of its rule, which is restored as the default.
		recording.KeepGroup = recording.RuleID
		if recording.Keep.Mode == "" {
			recording.Keep = models.RecordingKeep{Mode: models.RecordingKeepDefault}
		}
	}
	if recording.RuleID != "" && !restoredRules[recording.RuleID] {
		recording.RuleID = "" // rule missing from the backup (old export)
	}
	// Only the recordings of a restored rule follow the server's default
	// keep. Others (their rule deleted or missing, or single) keep what
	// applied when the backup was made, when it says, or else all.
	if recording.Keep.Mode == models.RecordingKeepDefault && (recording.KeepGroup == "" || !restoredRules[recording.KeepGroup]) {
		recording.Keep = models.RecordingKeep{Mode: models.RecordingKeepAll}
		if recording.EffectiveKeep != nil && recording.EffectiveKeep.Effective().Mode != models.RecordingKeepDefault {
			recording.Keep = recording.EffectiveKeep.Effective()
		}
	}
	recording.EffectiveKeep = nil
	return recording
}

// importDatabaseBytes parses JSON data and restores all tables in a transaction.
func (s *Service) importDatabaseBytes(data []byte) error {
	var export databaseExport
	if err := json.Unmarshal(data, &export); err != nil {
		return fmt.Errorf("unmarshal database export: %w", err)
	}

	ctx := context.Background()
	err := s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		// Clear durable data that does not cascade from users/accounts first.
		if err := clearNonCascadedBackupTables(ctx, tx); err != nil {
			return err
		}
		if err := clearSectionedBackupTables(ctx, tx, &export); err != nil {
			return err
		}

		// Delete all existing account/profile data. Profiles no longer cascade
		// from accounts, so remove them explicitly before inserting the backup.
		// User delete cascades notifications, hidden items, tombstones, recordings, etc.
		existingUsers, err := tx.Users().List(ctx)
		if err != nil {
			return fmt.Errorf("list existing users: %w", err)
		}
		for _, u := range existingUsers {
			if err := tx.Users().Delete(ctx, u.ID); err != nil {
				return fmt.Errorf("delete user %s: %w", u.ID, err)
			}
		}

		existingAccounts, err := tx.Accounts().List(ctx)
		if err != nil {
			return fmt.Errorf("list existing accounts: %w", err)
		}
		for _, a := range existingAccounts {
			if err := tx.Accounts().Delete(ctx, a.ID); err != nil {
				return fmt.Errorf("delete account %s: %w", a.ID, err)
			}
		}

		// Insert in FK dependency order
		for _, as := range export.Accounts {
			acct := as.ToAccount()
			if err := tx.Accounts().Create(ctx, &acct); err != nil {
				return fmt.Errorf("restore account %s: %w", acct.ID, err)
			}
		}
		for i := range export.Users {
			u := models.User(export.Users[i])
			if err := tx.Users().Create(ctx, &u); err != nil {
				return fmt.Errorf("restore user %s: %w", u.ID, err)
			}
		}
		for i := range export.NumbersStationProgress {
			progress := export.NumbersStationProgress[i]
			if err := tx.NumbersStation().Upsert(ctx, &progress); err != nil {
				return fmt.Errorf("restore numbers station progress for %s: %w", progress.AccountID, err)
			}
		}
		for i := range export.Sessions {
			if err := tx.Sessions().Create(ctx, &export.Sessions[i]); err != nil {
				return fmt.Errorf("restore session: %w", err)
			}
		}
		for i := range export.Invitations {
			if err := tx.Invitations().Create(ctx, &export.Invitations[i]); err != nil {
				return fmt.Errorf("restore invitation %s: %w", export.Invitations[i].ID, err)
			}
		}
		for i := range export.RemoteAccessInvites {
			inv := models.RemoteAccessInvite{
				ID: export.RemoteAccessInvites[i].ID, TokenHash: export.RemoteAccessInvites[i].TokenHash,
				ConnectionCode: export.RemoteAccessInvites[i].ConnectionCode,
				IrohInvite:     export.RemoteAccessInvites[i].IrohInvite, CreatedBy: export.RemoteAccessInvites[i].CreatedBy,
				PeerName: export.RemoteAccessInvites[i].PeerName, ExpiresAt: export.RemoteAccessInvites[i].ExpiresAt,
				UsedAt: export.RemoteAccessInvites[i].UsedAt, UsedByPeerID: export.RemoteAccessInvites[i].UsedByPeerID,
				RevokedAt: export.RemoteAccessInvites[i].RevokedAt, CreatedAt: export.RemoteAccessInvites[i].CreatedAt,
			}
			if err := tx.RemoteAccessInvites().Create(ctx, &inv); err != nil {
				return fmt.Errorf("restore remote access invite %s: %w", inv.ID, err)
			}
		}
		for i := range export.RemoteAccessPairings {
			pairing := models.RemoteAccessPairing{
				ID: export.RemoteAccessPairings[i].ID, InviteID: export.RemoteAccessPairings[i].InviteID,
				PeerID: export.RemoteAccessPairings[i].PeerID, CredentialHash: export.RemoteAccessPairings[i].CredentialHash,
				PeerName: export.RemoteAccessPairings[i].PeerName, CreatedBy: export.RemoteAccessPairings[i].CreatedBy,
				CreatedAt:           export.RemoteAccessPairings[i].CreatedAt,
				LastAuthenticatedAt: export.RemoteAccessPairings[i].LastAuthenticatedAt,
				RevokedAt:           export.RemoteAccessPairings[i].RevokedAt,
			}
			if err := tx.RemoteAccessPairings().Create(ctx, &pairing); err != nil {
				return fmt.Errorf("restore remote access pairing %s: %w", pairing.ID, err)
			}
		}
		for i := range export.ShareLinks {
			params := export.ShareLinks[i].Params
			if params == nil {
				params = map[string]string{}
			}
			link := models.ShareLink{
				Token: export.ShareLinks[i].Token, AccountID: export.ShareLinks[i].AccountID,
				IsMaster: export.ShareLinks[i].IsMaster, Label: export.ShareLinks[i].Label,
				Params: params, MaxUses: export.ShareLinks[i].MaxUses, UseCount: export.ShareLinks[i].UseCount,
				Active: export.ShareLinks[i].Active, CreatedAt: export.ShareLinks[i].CreatedAt,
				ExpiresAt: export.ShareLinks[i].ExpiresAt, LastUsedAt: export.ShareLinks[i].LastUsedAt,
			}
			if err := tx.ShareLinks().Create(ctx, &link); err != nil {
				return fmt.Errorf("restore share link: %w", err)
			}
		}
		for i := range export.Clients {
			c := export.Clients[i]
			if err := tx.Clients().Create(ctx, &c); err != nil {
				return fmt.Errorf("restore client %s: %w", c.ID, err)
			}
			if c.UserID != "" {
				if err := tx.Clients().UpsertProfile(ctx, models.ClientProfileAssociation{
					ClientID:    c.ID,
					UserID:      c.UserID,
					FirstSeenAt: c.FirstSeenAt,
					LastSeenAt:  c.LastSeenAt,
				}); err != nil {
					return fmt.Errorf("restore client profile %s/%s: %w", c.ID, c.UserID, err)
				}
			}
		}
		for userID, lists := range export.CustomLists {
			for _, entry := range lists {
				list := entry.List
				if err := tx.CustomLists().CreateList(ctx, userID, &list); err != nil {
					return fmt.Errorf("restore custom list %s: %w", list.ID, err)
				}
				for _, item := range entry.Items {
					it := item
					if err := tx.CustomLists().UpsertItem(ctx, list.ID, &it); err != nil {
						return fmt.Errorf("restore custom list %s item %s: %w", list.ID, it.Key(), err)
					}
				}
			}
		}
		clientLastUser := make(map[string]string, len(export.Clients))
		for _, c := range export.Clients {
			clientLastUser[c.ID] = c.UserID
		}
		for key, settings := range export.ClientSettings {
			cs := settings
			clientID, userID, ok := models.SplitClientSettingsKey(key)
			if !ok {
				clientID = key
				userID = clientLastUser[clientID]
			}
			if userID == "" {
				return fmt.Errorf("restore client settings %s: missing user id", key)
			}
			if err := tx.ClientSettings().Upsert(ctx, clientID, userID, &cs); err != nil {
				return fmt.Errorf("restore client settings %s/%s: %w", clientID, userID, err)
			}
			// Ensure association exists when settings imply a person×device pair
			if err := tx.Clients().UpsertProfile(ctx, models.ClientProfileAssociation{
				ClientID: clientID,
				UserID:   userID,
			}); err != nil {
				return fmt.Errorf("restore client profile from settings %s/%s: %w", clientID, userID, err)
			}
		}
		for userID, settings := range export.UserSettings {
			us := settings
			if err := tx.UserSettings().Upsert(ctx, userID, &us); err != nil {
				return fmt.Errorf("restore user settings %s: %w", userID, err)
			}
		}
		for userID, items := range export.Watchlist {
			if err := tx.Watchlist().BulkUpsert(ctx, userID, items); err != nil {
				return fmt.Errorf("restore watchlist for %s: %w", userID, err)
			}
		}
		for userID, items := range export.WatchlistTombstones {
			if err := tx.Watchlist().BulkUpsertTombstones(ctx, userID, items); err != nil {
				return fmt.Errorf("restore watchlist tombstones for %s: %w", userID, err)
			}
		}
		for userID, items := range export.HiddenItems {
			if err := tx.HiddenItems().BulkUpsert(ctx, userID, items); err != nil {
				return fmt.Errorf("restore hidden items for %s: %w", userID, err)
			}
		}
		for userID, items := range export.WatchHistory {
			if err := tx.WatchHistory().BulkUpsert(ctx, userID, items); err != nil {
				return fmt.Errorf("restore watch history for %s: %w", userID, err)
			}
		}
		for userID, items := range export.PlaybackProgress {
			if err := tx.PlaybackProgress().BulkUpsert(ctx, userID, items); err != nil {
				return fmt.Errorf("restore playback progress for %s: %w", userID, err)
			}
		}
		for userID, prefs := range export.ContentPreferences {
			for _, pref := range prefs {
				p := pref
				if err := tx.ContentPreferences().Upsert(ctx, userID, &p); err != nil {
					return fmt.Errorf("restore content preference for %s: %w", userID, err)
				}
			}
		}
		for userID, prefs := range export.SeriesOrdering {
			for _, pref := range prefs {
				p := pref
				if err := tx.SeriesOrdering().Upsert(ctx, userID, &p); err != nil {
					return fmt.Errorf("restore series ordering for %s: %w", userID, err)
				}
			}
		}
		for i := range export.NotificationChannels {
			channel := export.NotificationChannels[i]
			if err := tx.Notifications().CreateChannel(ctx, &channel); err != nil {
				return fmt.Errorf("restore notification channel %s: %w", channel.ID, err)
			}
		}
		for i := range export.NotificationObservations {
			observation := export.NotificationObservations[i]
			if err := tx.Notifications().UpsertObservation(ctx, &observation); err != nil {
				return fmt.Errorf("restore notification observation %s/%s: %w", observation.ProfileID, observation.ItemKey, err)
			}
		}
		for i := range export.LocalMediaLibraries {
			library := export.LocalMediaLibraries[i]
			if err := tx.LocalMedia().CreateLibrary(ctx, &library); err != nil {
				return fmt.Errorf("restore local media library %s: %w", library.ID, err)
			}
		}
		for i := range export.LocalMediaItems {
			item := export.LocalMediaItems[i]
			restored := models.LocalMediaItem{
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
			}
			if err := tx.LocalMedia().UpsertItem(ctx, &restored); err != nil {
				return fmt.Errorf("restore local media item %s: %w", restored.ID, err)
			}
		}
		for i := range export.RemoteMediaLibraries {
			library := export.RemoteMediaLibraries[i]
			if err := tx.RemoteMedia().CreateLibrary(ctx, &library); err != nil {
				return fmt.Errorf("restore remote media library %s: %w", library.ID, err)
			}
		}
		for i := range export.RemoteMediaItems {
			item := export.RemoteMediaItems[i]
			if err := tx.RemoteMedia().UpsertItem(ctx, &item); err != nil {
				return fmt.Errorf("restore remote media item %s: %w", item.ID, err)
			}
		}
		for libraryID, policy := range export.LibraryAccessPolicies {
			policy.LibraryID = libraryID
			if err := tx.LibraryAccess().Set(ctx, policy); err != nil {
				return fmt.Errorf("restore library access policy %s: %w", libraryID, err)
			}
		}
		// Rules first: recordings reference them via rule_id (FK). Backups made
		// before rules were exported have no recordingRules section; their
		// recordings fall back to rule_id "" below so the restore still succeeds.
		restoredRules := make(map[string]bool, len(export.RecordingRules))
		for i := range export.RecordingRules {
			rule := export.RecordingRules[i]
			if err := tx.RecordingRules().CreateRule(ctx, &rule); err != nil {
				return fmt.Errorf("restore recording rule %s: %w", rule.ID, err)
			}
			restoredRules[rule.ID] = true
		}
		for i := range export.Recordings {
			recording := restoredRecording(export.Recordings[i], restoredRules)
			if err := tx.Recordings().Create(ctx, &recording); err != nil {
				return fmt.Errorf("restore recording %s: %w", recording.ID, err)
			}
		}
		for _, preset := range export.QualityPresets {
			if preset == nil {
				continue
			}
			if err := tx.QualityPresets().SavePreset(ctx, preset); err != nil {
				return fmt.Errorf("restore quality preset %s: %w", preset.ID, err)
			}
		}
		// Title presets after the presets they name (no FK, but keep the order).
		for _, rec := range export.TitleQualityPresets {
			if rec.UserID == "" || rec.ContentID == "" || rec.PresetID == "" {
				continue
			}
			if err := tx.QualityPresets().SetTitlePreset(ctx, rec.UserID, rec.ClientID, rec.ContentID, rec.PresetID); err != nil {
				return fmt.Errorf("restore title quality preset %s/%s: %w", rec.UserID, rec.ContentID, err)
			}
		}
		// Teams first: links reference them via team_id (FK). A link whose team
		// is missing from the backup is skipped rather than failing the restore.
		restoredTeams := make(map[string]bool, len(export.SportsTeams))
		for _, team := range export.SportsTeams {
			if err := tx.SportsLinks().UpsertTeam(ctx, team); err != nil {
				return fmt.Errorf("restore sports team %s: %w", team.ID, err)
			}
			restoredTeams[team.ID] = true
		}
		for _, link := range export.SportsTeamChannelLinks {
			if !restoredTeams[link.TeamID] {
				continue
			}
			if err := tx.SportsLinks().RestoreLink(ctx, link); err != nil {
				return fmt.Errorf("restore sports team channel link %s: %w", link.ID, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("database restore transaction: %w", err)
	}

	log.Printf("[backup] Database restored: %d accounts, %d users, %d sessions, %d notification channels, %d local libraries, %d remote libraries",
		len(export.Accounts), len(export.Users), len(export.Sessions),
		len(export.NotificationChannels), len(export.LocalMediaLibraries), len(export.RemoteMediaLibraries))
	return nil
}

// nonNilSlice returns s, or an empty slice when s is nil, so the section is
// marshaled as [] instead of null.
func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// clearSectionedBackupTables clears tables whose backup section is present in
// the export. Backups made before a section existed leave that table as is.
func clearSectionedBackupTables(ctx context.Context, tx *datastore.Tx, export *databaseExport) error {
	if export.TitleQualityPresets != nil {
		existing, err := tx.QualityPresets().ListTitlePresets(ctx)
		if err != nil {
			return fmt.Errorf("list title quality presets for clear: %w", err)
		}
		for _, rec := range existing {
			if err := tx.QualityPresets().SetTitlePreset(ctx, rec.UserID, rec.ClientID, rec.ContentID, ""); err != nil {
				return fmt.Errorf("clear title quality preset: %w", err)
			}
		}
	}
	if export.SportsTeams != nil || export.SportsTeamChannelLinks != nil {
		if err := tx.SportsLinks().DeleteAllTeams(ctx); err != nil {
			return fmt.Errorf("clear sports teams: %w", err)
		}
	}
	return nil
}

// clearNonCascadedBackupTables removes durable rows that are not FK-cascaded from
// users/accounts so restore can re-insert backup data without conflicts.
func clearNonCascadedBackupTables(ctx context.Context, tx *datastore.Tx) error {
	presets, err := tx.QualityPresets().ListPresets(ctx)
	if err != nil {
		return fmt.Errorf("list quality presets for clear: %w", err)
	}
	for _, p := range presets {
		if err := tx.QualityPresets().DeletePreset(ctx, p.ID); err != nil {
			return fmt.Errorf("clear quality preset %s: %w", p.ID, err)
		}
	}
	if err := tx.ShareLinks().DeleteAll(ctx); err != nil {
		return fmt.Errorf("clear share links: %w", err)
	}
	if err := tx.SeriesOrdering().DeleteAll(ctx); err != nil {
		return fmt.Errorf("clear series ordering: %w", err)
	}

	// Library access grants reference accounts/profiles; clear policies first.
	policies, err := tx.LibraryAccess().List(ctx)
	if err != nil {
		return fmt.Errorf("list library access policies for clear: %w", err)
	}
	for libraryID := range policies {
		if err := tx.LibraryAccess().Delete(ctx, libraryID); err != nil {
			return fmt.Errorf("clear library access policy %s: %w", libraryID, err)
		}
	}

	localLibraries, err := tx.LocalMedia().ListLibraries(ctx)
	if err != nil {
		return fmt.Errorf("list local media libraries for clear: %w", err)
	}
	for _, library := range localLibraries {
		if err := tx.LocalMedia().DeleteLibrary(ctx, library.ID); err != nil {
			return fmt.Errorf("clear local media library %s: %w", library.ID, err)
		}
	}

	remoteLibraries, err := tx.RemoteMedia().ListLibraries(ctx)
	if err != nil {
		return fmt.Errorf("list remote media libraries for clear: %w", err)
	}
	for _, library := range remoteLibraries {
		if err := tx.RemoteMedia().DeleteLibrary(ctx, library.ID); err != nil {
			return fmt.Errorf("clear remote media library %s: %w", library.ID, err)
		}
	}
	return nil
}

// exportDatabaseToZip queries all tables and writes database.json into the ZIP.
func (s *Service) exportDatabaseToZip(zipWriter *zip.Writer) (string, error) {
	data, err := s.exportDatabaseBytes()
	if err != nil {
		return "", err
	}

	hasher := sha256.New()
	hasher.Write(data)
	checksum := hex.EncodeToString(hasher.Sum(nil))

	writer, err := zipWriter.Create("database.json")
	if err != nil {
		return "", fmt.Errorf("create database.json in zip: %w", err)
	}
	if _, err := writer.Write(data); err != nil {
		return "", fmt.Errorf("write database.json: %w", err)
	}
	return checksum, nil
}

// importDatabaseFromZip reads database.json from the ZIP and restores all tables.
func (s *Service) importDatabaseFromZip(file *zip.File) (string, error) {
	rc, err := file.Open()
	if err != nil {
		return "", fmt.Errorf("open database.json: %w", err)
	}
	defer rc.Close()

	data, err := io.ReadAll(rc)
	if err != nil {
		return "", fmt.Errorf("read database.json: %w", err)
	}

	hasher := sha256.New()
	hasher.Write(data)
	checksum := hex.EncodeToString(hasher.Sum(nil))

	if err := s.importDatabaseBytes(data); err != nil {
		return "", err
	}
	return checksum, nil
}
