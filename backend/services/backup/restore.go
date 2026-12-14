package backup

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/qualityprofiles"
)

// RestoreBackupUpload restores a backup supplied by the caller without adding it
// to the managed backup list. The upload is staged on disk because archive/zip
// requires random access to the archive.
func (s *Service) RestoreBackupUpload(reader io.Reader, sourceName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if reader == nil {
		return errors.New("backup file is required")
	}
	if !strings.EqualFold(filepath.Ext(sourceName), ".zip") {
		return errors.New("backup file must be a ZIP archive")
	}

	tmpFile, err := os.CreateTemp(s.backupDir, ".restore-upload-*.zip")
	if err != nil {
		return fmt.Errorf("stage uploaded backup: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := io.Copy(tmpFile, reader); err != nil {
		tmpFile.Close()
		return fmt.Errorf("stage uploaded backup: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("stage uploaded backup: %w", err)
	}

	return s.restoreBackupFile(tmpPath, filepath.Base(sourceName))
}

func (s *Service) restoreBackupFile(backupPath, sourceName string) error {
	// Read and validate manifest
	manifest, err := s.readManifest(backupPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}

	log.Printf("[backup] Restoring from backup: %s (created %s)", sourceName, manifest.CreatedAt.Format(time.RFC3339))

	// Open zip for reading
	reader, err := zip.OpenReader(backupPath)
	if err != nil {
		return fmt.Errorf("open backup: %w", err)
	}
	defer reader.Close()

	// In DB mode, restore database.json before mutating file-based settings.
	// This avoids reporting a failed restore after settings have already changed.
	databaseRestored := false
	if s.useDB() {
		for _, file := range reader.File {
			if file.Name != "database.json" {
				continue
			}
			expectedChecksum, ok := manifest.Files[file.Name]
			if !ok {
				return fmt.Errorf("database.json missing from manifest")
			}
			checksum, err := s.importDatabaseFromZip(file)
			if err != nil {
				return fmt.Errorf("restore database: %w", err)
			}
			if checksum != expectedChecksum {
				return fmt.Errorf("checksum mismatch for database.json")
			}
			databaseRestored = true
			log.Printf("[backup] Restored database.json (PostgreSQL import)")
			break
		}
		if !databaseRestored {
			if _, ok := manifest.Files["database.json"]; ok {
				return fmt.Errorf("database.json missing from backup")
			}
		}
	}

	// Extract files
	restoredCount := 0
	if databaseRestored {
		restoredCount++
	}
	for _, file := range reader.File {
		// Skip manifest
		if file.Name == "manifest.json" {
			continue
		}

		// Only restore known files
		if !isRestorableBackupFile(file.Name) {
			log.Printf("[backup] Skipping unknown file in backup: %s", file.Name)
			continue
		}
		expectedChecksum, ok := manifest.Files[file.Name]
		if !ok {
			log.Printf("[backup] Skipping file missing from manifest: %s", file.Name)
			continue
		}

		// Handle database.json restore into PostgreSQL
		if file.Name == "database.json" && s.useDB() {
			if !databaseRestored {
				return fmt.Errorf("database.json was not restored")
			}
			continue
		}

		destPath := s.sourcePath(file.Name)

		// Ensure parent directory exists
		if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
			return fmt.Errorf("create directory for %s: %w", file.Name, err)
		}

		// Extract file to temp path first
		tmpPath := destPath + ".restore.tmp"
		checksum, err := s.extractFile(file, tmpPath)
		if err != nil {
			os.Remove(tmpPath)
			return fmt.Errorf("extract %s: %w", file.Name, err)
		}

		// Verify checksum
		if checksum != expectedChecksum {
			os.Remove(tmpPath)
			return fmt.Errorf("checksum mismatch for %s", file.Name)
		}

		// Atomic rename
		if err := os.Rename(tmpPath, destPath); err != nil {
			os.Remove(tmpPath)
			return fmt.Errorf("finalize %s: %w", file.Name, err)
		}

		restoredCount++
		log.Printf("[backup] Restored %s", file.Name)
	}

	log.Printf("[backup] Restore completed: %d files restored from %s", restoredCount, sourceName)
	return nil
}

func isRestorableBackupFile(name string) bool {
	if name == "database.json" {
		return true
	}
	for _, allowed := range backupFiles {
		if name == allowed {
			return true
		}
	}
	return false
}

// extractFile extracts a file from the zip archive
func (s *Service) extractFile(file *zip.File, destPath string) (string, error) {
	rc, err := file.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	outFile, err := os.Create(destPath)
	if err != nil {
		return "", err
	}
	defer outFile.Close()

	hasher := sha256.New()
	writer := io.MultiWriter(outFile, hasher)

	if _, err := io.Copy(writer, rc); err != nil {
		return "", err
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// GetBackupReader returns a reader for downloading a backup file
func (s *Service) GetBackupReader(filename string) (io.ReadCloser, int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Validate filename
	if strings.Contains(filename, "/") || strings.Contains(filename, "\\") || strings.HasPrefix(filename, ".") {
		return nil, 0, errors.New("invalid backup filename")
	}

	if !strings.HasPrefix(filename, "mediastorm_backup_") || !strings.HasSuffix(filename, ".zip") {
		return nil, 0, errors.New("invalid backup filename format")
	}

	backupPath := filepath.Join(s.backupDir, filename)

	file, err := os.Open(backupPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, errors.New("backup not found")
		}
		return nil, 0, err
	}

	stat, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, 0, err
	}

	return file, stat.Size(), nil
}

// CleanupOldBackups removes old backups based on retention settings
func (s *Service) CleanupOldBackups() (int, error) {
	settings, err := s.configManager.Load()
	if err != nil {
		return 0, fmt.Errorf("load settings: %w", err)
	}

	retention := settings.BackupRetention
	if retention.RetentionDays == 0 && retention.RetentionCount == 0 {
		// No cleanup configured
		return 0, nil
	}

	backups, err := s.ListBackups()
	if err != nil {
		return 0, fmt.Errorf("list backups: %w", err)
	}

	// Track which backups to delete
	toDelete := make(map[string]bool)

	// Apply retention days rule
	if retention.RetentionDays > 0 {
		cutoff := time.Now().UTC().AddDate(0, 0, -retention.RetentionDays)
		for _, backup := range backups {
			if backup.Type == BackupTypePreRestore {
				continue // safety net taken before a restore; only deleted manually
			}
			if backup.CreatedAt.Before(cutoff) {
				toDelete[backup.Filename] = true
			}
		}
	}

	// Apply retention count rule (keep newest N backups)
	// Backups are sorted newest first; pre_restore backups are never pruned and
	// do not count against the limit.
	kept := 0
	for _, backup := range backups {
		if backup.Type == BackupTypePreRestore {
			continue
		}
		kept++
		if retention.RetentionCount > 0 && kept > retention.RetentionCount {
			toDelete[backup.Filename] = true
		}
	}

	// Delete marked backups
	deleted := 0
	for filename := range toDelete {
		if err := s.DeleteBackup(filename); err != nil {
			log.Printf("[backup] Warning: failed to delete old backup %s: %v", filename, err)
			continue
		}
		deleted++
	}

	if deleted > 0 {
		log.Printf("[backup] Cleaned up %d old backups", deleted)
	}

	return deleted, nil
}

// ExportDatabaseJSON returns the full database as portable JSON bytes.
func (s *Service) ExportDatabaseJSON() ([]byte, error) {
	if !s.useDB() {
		return nil, errors.New("database export requires PostgreSQL")
	}
	return s.exportDatabaseBytes()
}

// ImportDatabaseJSON imports data from portable JSON bytes into the database.
func (s *Service) ImportDatabaseJSON(data []byte) error {
	if !s.useDB() {
		return errors.New("database import requires PostgreSQL")
	}
	return s.importDatabaseBytes(data)
}

// --- PostgreSQL database export/import ---

// rawUser aliases models.User to bypass MarshalJSON so PinHash is preserved in exports.
type rawUser models.User

// rawShareLink preserves fields that API responses intentionally omit.
type rawShareLink struct {
	Token      string            `json:"token"`
	AccountID  string            `json:"accountId"`
	IsMaster   bool              `json:"isMaster"`
	Label      string            `json:"label,omitempty"`
	Params     map[string]string `json:"params"`
	MaxUses    int               `json:"maxUses"`
	UseCount   int               `json:"useCount"`
	Active     bool              `json:"active"`
	CreatedAt  time.Time         `json:"createdAt"`
	ExpiresAt  time.Time         `json:"expiresAt"`
	LastUsedAt *time.Time        `json:"lastUsedAt,omitempty"`
}

// rawRemoteAccessInvite preserves TokenHash, which is omitted from API JSON.
type rawRemoteAccessInvite struct {
	ID             string     `json:"id"`
	TokenHash      string     `json:"tokenHash"`
	ConnectionCode string     `json:"connectionCode,omitempty"`
	IrohInvite     string     `json:"irohInvite,omitempty"`
	CreatedBy      string     `json:"createdBy"`
	PeerName       string     `json:"peerName"`
	ExpiresAt      time.Time  `json:"expiresAt"`
	UsedAt         *time.Time `json:"usedAt,omitempty"`
	UsedByPeerID   string     `json:"usedByPeerId,omitempty"`
	RevokedAt      *time.Time `json:"revokedAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
}

type rawRemoteAccessPairing struct {
	ID                  string     `json:"id"`
	InviteID            *string    `json:"inviteId,omitempty"`
	PeerID              string     `json:"peerId"`
	CredentialHash      string     `json:"credentialHash"`
	PeerName            string     `json:"peerName,omitempty"`
	CreatedBy           string     `json:"createdBy"`
	CreatedAt           time.Time  `json:"createdAt"`
	LastAuthenticatedAt *time.Time `json:"lastAuthenticatedAt,omitempty"`
	RevokedAt           *time.Time `json:"revokedAt,omitempty"`
}

// localMediaItemExport includes file path fields that API models hide with json:"-".
type localMediaItemExport struct {
	ID               string                       `json:"id"`
	LibraryID        string                       `json:"libraryId"`
	RelativePath     string                       `json:"relativePath"`
	FilePath         string                       `json:"filePath"`
	FileName         string                       `json:"fileName"`
	LibraryType      models.LocalMediaLibraryType `json:"libraryType"`
	DetectedTitle    string                       `json:"detectedTitle,omitempty"`
	DetectedYear     int                          `json:"detectedYear,omitempty"`
	SeasonNumber     int                          `json:"seasonNumber,omitempty"`
	EpisodeNumber    int                          `json:"episodeNumber,omitempty"`
	Confidence       float64                      `json:"confidence"`
	MatchStatus      models.LocalMediaMatchStatus `json:"matchStatus"`
	MatchedTitleID   string                       `json:"matchedTitleId,omitempty"`
	MatchedMediaType string                       `json:"matchedMediaType,omitempty"`
	MatchedName      string                       `json:"matchedName,omitempty"`
	MatchedYear      int                          `json:"matchedYear,omitempty"`
	IsMissing        bool                         `json:"isMissing,omitempty"`
	MissingSince     *time.Time                   `json:"missingSince,omitempty"`
	Metadata         *models.Title                `json:"metadata,omitempty"`
	Probe            *models.LocalMediaProbe      `json:"probe,omitempty"`
	SizeBytes        int64                        `json:"sizeBytes"`
	ModifiedAt       *time.Time                   `json:"modifiedAt,omitempty"`
	LastScannedAt    *time.Time                   `json:"lastScannedAt,omitempty"`
	LastSeenScanID   string                       `json:"lastSeenScanId,omitempty"`
	CreatedAt        time.Time                    `json:"createdAt"`
	UpdatedAt        time.Time                    `json:"updatedAt"`
}

// databaseExport is the JSON structure for database backups.
//
// Intentionally excluded (regenerable / ephemeral / system):
//   - prequeue, prewarm (warm cache, expires)
//   - notification_progress_messages (live Discord message IDs)
//   - import_queue, file_health, media_files, queue_stats
//   - goose_db_version, app_data_migrations
//   - quality_snapshot_cache (downloaded TRaSH archives, refetched on demand)
//
// Global app settings (scheduled tasks / automations / scrapers / indexers / etc.)
// live in settings.json and are backed up as a separate archive member.
type databaseExport struct {
	Version                  string                                 `json:"version"`
	ExportedAt               time.Time                              `json:"exportedAt"`
	Accounts                 []models.AccountStorage                `json:"accounts"`
	Users                    []rawUser                              `json:"users"`
	Sessions                 []models.Session                       `json:"sessions"`
	Invitations              []models.Invitation                    `json:"invitations"`
	RemoteAccessInvites      []rawRemoteAccessInvite                `json:"remoteAccessInvites,omitempty"`
	RemoteAccessPairings     []rawRemoteAccessPairing               `json:"remoteAccessPairings,omitempty"`
	ShareLinks               []rawShareLink                         `json:"shareLinks,omitempty"`
	Clients                  []models.Client                        `json:"clients"`
	ClientSettings           map[string]models.ClientFilterSettings `json:"clientSettings"`
	UserSettings             map[string]models.UserSettings         `json:"userSettings"`
	Watchlist                map[string][]models.WatchlistItem      `json:"watchlist"`
	WatchlistTombstones      map[string][]models.WatchlistTombstone `json:"watchlistTombstones,omitempty"`
	HiddenItems              map[string][]models.HiddenItem         `json:"hiddenItems,omitempty"`
	WatchHistory             map[string][]models.WatchHistoryItem   `json:"watchHistory"`
	PlaybackProgress         map[string][]models.PlaybackProgress   `json:"playbackProgress"`
	ContentPreferences       map[string][]models.ContentPreference  `json:"contentPreferences"`
	SeriesOrdering           map[string][]models.SeriesOrderingPref `json:"seriesOrdering,omitempty"`
	CustomLists              map[string][]customListExport          `json:"customLists"`
	NotificationChannels     []models.NotificationChannel           `json:"notificationChannels,omitempty"`
	NotificationObservations []models.NotificationObservation       `json:"notificationObservations,omitempty"`
	LocalMediaLibraries      []models.LocalMediaLibrary             `json:"localMediaLibraries,omitempty"`
	LocalMediaItems          []localMediaItemExport                 `json:"localMediaItems,omitempty"`
	RemoteMediaLibraries     []models.RemoteMediaLibrary            `json:"remoteMediaLibraries,omitempty"`
	RemoteMediaItems         []models.RemoteMediaItem               `json:"remoteMediaItems,omitempty"`
	LibraryAccessPolicies    map[string]models.LibraryAccessPolicy  `json:"libraryAccessPolicies,omitempty"`
	RecordingRules           []models.RecordingRule                 `json:"recordingRules,omitempty"`
	Recordings               []models.Recording                     `json:"recordings,omitempty"`
	NumbersStationProgress   []models.NumbersStationProgress        `json:"numbersStationProgress"`
	QualityPresets           []*qualityprofiles.Preset              `json:"qualityPresets,omitempty"`
	// The sections below are always written (as [] when empty, never omitted)
	// so restore can tell "backup has none" from "backup predates the section":
	// a nil slice after decoding means an older backup, and the existing rows
	// are then left in place rather than cleared.
	TitleQualityPresets    []qualityprofiles.TitlePresetRecord `json:"titleQualityPresets"`
	SportsTeams            []models.SportsTeamRecord           `json:"sportsTeams"`
	SportsTeamChannelLinks []models.SportsTeamChannelLink      `json:"sportsTeamChannelLinks"`
}

type customListExport struct {
	List  models.CustomList      `json:"list"`
	Items []models.WatchlistItem `json:"items"`
}
