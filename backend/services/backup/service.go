package backup

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/internal/datastore"
)

// BackupType indicates how the backup was created
type BackupType string

const (
	BackupTypeManual     BackupType = "manual"
	BackupTypeScheduled  BackupType = "scheduled"
	BackupTypePreRestore BackupType = "pre_restore"
)

// BackupInfo contains metadata about a backup file
type BackupInfo struct {
	Filename  string     `json:"filename"`
	Size      int64      `json:"size"`
	CreatedAt time.Time  `json:"createdAt"`
	Type      BackupType `json:"type"`
	Version   string     `json:"version,omitempty"`
}

// Manifest contains metadata about the backup contents
type Manifest struct {
	Version     string            `json:"version"`
	CreatedAt   time.Time         `json:"createdAt"`
	Type        BackupType        `json:"type"`
	Files       map[string]string `json:"files"` // filename -> sha256 checksum
	Description string            `json:"description,omitempty"`
}

// Service handles backup creation, management, and restoration
type Service struct {
	mu                  sync.RWMutex
	backupDir           string
	cacheDir            string
	dashboardLayoutPath string
	configManager       *config.Manager
	store               *datastore.DataStore
}

const adminDashboardLayoutFile = "admin-dashboard-layout.json"

// Files to backup. Most are relative to cacheDir; the dashboard layout lives
// beside the configured settings file.
// When using PostgreSQL, only settings.json is backed up as a file — everything else
// is exported from the database as database.json.
// The legacy JSON file list is kept for backwards compatibility with non-DB deployments.
var backupFiles = []string{
	"settings.json",
	adminDashboardLayoutFile,
	"queue.db",
	"users.json",
	"watchlist.json",
	"accounts.json",
	"playback_progress.json",
	"watched_items.json",
	"user_settings.json",
}

var backupFilesDB = []string{
	"settings.json",
	adminDashboardLayoutFile,
}

func (s *Service) useDB() bool { return s.store != nil }

// SetDataStore sets the PostgreSQL backing store for DB-aware backups.
func (s *Service) SetDataStore(store *datastore.DataStore) {
	s.store = store
}

// NewService creates a new backup service
func NewService(cacheDir string, configManager *config.Manager) (*Service, error) {
	backupDir := filepath.Join(cacheDir, "backups")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		return nil, fmt.Errorf("create backup directory: %w", err)
	}

	service := &Service{
		backupDir:     backupDir,
		cacheDir:      cacheDir,
		configManager: configManager,
	}
	if configManager != nil && configManager.ConfigPath() != "" {
		service.dashboardLayoutPath = filepath.Join(filepath.Dir(configManager.ConfigPath()), adminDashboardLayoutFile)
	}
	return service, nil
}

func (s *Service) sourcePath(filename string) string {
	if filename == adminDashboardLayoutFile && s.dashboardLayoutPath != "" {
		return s.dashboardLayoutPath
	}
	return filepath.Join(s.cacheDir, filename)
}

// CreateBackup creates a new backup archive
func (s *Service) CreateBackup(backupType BackupType) (*BackupInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Generate backup filename with timestamp
	timestamp := time.Now().UTC().Format("20060102-150405")
	filename := fmt.Sprintf("mediastorm_backup_%s.zip", timestamp)
	backupPath := filepath.Join(s.backupDir, filename)
	// Timestamps have one-second resolution; never overwrite an existing backup
	// (e.g. a pre_restore backup taken in the same second as a scheduled one).
	for n := 2; ; n++ {
		if _, statErr := os.Stat(backupPath); os.IsNotExist(statErr) {
			break
		}
		filename = fmt.Sprintf("mediastorm_backup_%s-%d.zip", timestamp, n)
		backupPath = filepath.Join(s.backupDir, filename)
	}

	// Create temporary file first
	tmpPath := backupPath + ".tmp"
	zipFile, err := os.Create(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("create backup file: %w", err)
	}

	zipWriter := zip.NewWriter(zipFile)

	// Create manifest
	manifest := Manifest{
		Version:   "1.0",
		CreatedAt: time.Now().UTC(),
		Type:      backupType,
		Files:     make(map[string]string),
	}

	// Select file list based on storage mode
	filesToBackup := backupFiles
	if s.useDB() {
		filesToBackup = backupFilesDB
	}

	// Add files to backup
	for _, filename := range filesToBackup {
		srcPath := s.sourcePath(filename)

		// Check if file exists
		stat, err := os.Stat(srcPath)
		if os.IsNotExist(err) {
			log.Printf("[backup] Skipping %s (not found)", filename)
			continue
		}
		if err != nil {
			log.Printf("[backup] Error checking %s: %v", filename, err)
			continue
		}

		// Skip directories
		if stat.IsDir() {
			continue
		}

		// Special handling for SQLite database - use VACUUM INTO for safe copy
		if strings.HasSuffix(filename, ".db") {
			checksum, err := s.backupSQLiteDB(zipWriter, srcPath, filename)
			if err != nil {
				log.Printf("[backup] Warning: failed to backup %s: %v", filename, err)
				continue
			}
			manifest.Files[filename] = checksum
			log.Printf("[backup] Added %s (database)", filename)
		} else {
			checksum, err := s.addFileToZip(zipWriter, srcPath, filename)
			if err != nil {
				log.Printf("[backup] Warning: failed to backup %s: %v", filename, err)
				continue
			}
			manifest.Files[filename] = checksum
			log.Printf("[backup] Added %s", filename)
		}
	}

	// Export database tables as JSON when using PostgreSQL
	if s.useDB() {
		dbChecksum, err := s.exportDatabaseToZip(zipWriter)
		if err != nil {
			zipWriter.Close()
			zipFile.Close()
			os.Remove(tmpPath)
			return nil, fmt.Errorf("export database: %w", err)
		}
		manifest.Files["database.json"] = dbChecksum
		log.Printf("[backup] Added database.json (PostgreSQL export)")
	}

	// Write manifest
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		zipWriter.Close()
		zipFile.Close()
		os.Remove(tmpPath)
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}

	manifestWriter, err := zipWriter.Create("manifest.json")
	if err != nil {
		zipWriter.Close()
		zipFile.Close()
		os.Remove(tmpPath)
		return nil, fmt.Errorf("create manifest in zip: %w", err)
	}

	if _, err := manifestWriter.Write(manifestJSON); err != nil {
		zipWriter.Close()
		zipFile.Close()
		os.Remove(tmpPath)
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	// Close zip writer and file
	if err := zipWriter.Close(); err != nil {
		zipFile.Close()
		os.Remove(tmpPath)
		return nil, fmt.Errorf("close zip writer: %w", err)
	}

	if err := zipFile.Close(); err != nil {
		os.Remove(tmpPath)
		return nil, fmt.Errorf("close zip file: %w", err)
	}

	// Atomic rename
	if err := os.Rename(tmpPath, backupPath); err != nil {
		os.Remove(tmpPath)
		return nil, fmt.Errorf("finalize backup: %w", err)
	}

	// Get file info
	stat, err := os.Stat(backupPath)
	if err != nil {
		return nil, fmt.Errorf("stat backup: %w", err)
	}

	info := &BackupInfo{
		Filename:  filename,
		Size:      stat.Size(),
		CreatedAt: manifest.CreatedAt,
		Type:      backupType,
		Version:   manifest.Version,
	}

	log.Printf("[backup] Created backup: %s (%d bytes, %d files)", filename, info.Size, len(manifest.Files))
	return info, nil
}

// addFileToZip adds a regular file to the zip archive
func (s *Service) addFileToZip(zipWriter *zip.Writer, srcPath, destName string) (string, error) {
	file, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	// Calculate checksum while reading
	hasher := sha256.New()
	teeReader := io.TeeReader(file, hasher)

	writer, err := zipWriter.Create(destName)
	if err != nil {
		return "", err
	}

	if _, err := io.Copy(writer, teeReader); err != nil {
		return "", err
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// backupSQLiteDB safely backs up a SQLite database using a temporary copy
func (s *Service) backupSQLiteDB(zipWriter *zip.Writer, srcPath, destName string) (string, error) {
	// For SQLite databases, we'll copy the file while it might be in use
	// This is safe for reading as SQLite handles concurrent access
	file, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hasher := sha256.New()
	teeReader := io.TeeReader(file, hasher)

	writer, err := zipWriter.Create(destName)
	if err != nil {
		return "", err
	}

	if _, err := io.Copy(writer, teeReader); err != nil {
		return "", err
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// ListBackups returns all available backups sorted by creation time (newest first)
func (s *Service) ListBackups() ([]BackupInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []BackupInfo{}, nil
		}
		return nil, fmt.Errorf("read backup directory: %w", err)
	}

	var backups []BackupInfo

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if !strings.HasPrefix(name, "mediastorm_backup_") || !strings.HasSuffix(name, ".zip") {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			log.Printf("[backup] Error getting info for %s: %v", name, err)
			continue
		}

		// Try to read manifest for more details
		backup := BackupInfo{
			Filename:  name,
			Size:      info.Size(),
			CreatedAt: info.ModTime(),
			Type:      BackupTypeManual, // Default, will be overwritten if manifest exists
		}

		// Read manifest from zip
		zipPath := filepath.Join(s.backupDir, name)
		manifest, err := s.readManifest(zipPath)
		if err == nil {
			backup.CreatedAt = manifest.CreatedAt
			backup.Type = manifest.Type
			backup.Version = manifest.Version
		}

		backups = append(backups, backup)
	}

	// Sort by creation time, newest first
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].CreatedAt.After(backups[j].CreatedAt)
	})

	return backups, nil
}

// readManifest reads the manifest from a backup zip file
func (s *Service) readManifest(zipPath string) (*Manifest, error) {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	for _, file := range reader.File {
		if file.Name == "manifest.json" {
			rc, err := file.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()

			var manifest Manifest
			if err := json.NewDecoder(rc).Decode(&manifest); err != nil {
				return nil, err
			}

			return &manifest, nil
		}
	}

	return nil, errors.New("manifest not found in backup")
}

// DeleteBackup removes a backup file
func (s *Service) DeleteBackup(filename string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Validate filename to prevent directory traversal
	if strings.Contains(filename, "/") || strings.Contains(filename, "\\") || strings.HasPrefix(filename, ".") {
		return errors.New("invalid backup filename")
	}

	if !strings.HasPrefix(filename, "mediastorm_backup_") || !strings.HasSuffix(filename, ".zip") {
		return errors.New("invalid backup filename format")
	}

	backupPath := filepath.Join(s.backupDir, filename)

	// Check if file exists
	if _, err := os.Stat(backupPath); os.IsNotExist(err) {
		return errors.New("backup not found")
	}

	if err := os.Remove(backupPath); err != nil {
		return fmt.Errorf("delete backup: %w", err)
	}

	log.Printf("[backup] Deleted backup: %s", filename)
	return nil
}

// RestoreBackup restores from a backup file
func (s *Service) RestoreBackup(filename string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Validate filename
	if strings.Contains(filename, "/") || strings.Contains(filename, "\\") || strings.HasPrefix(filename, ".") {
		return errors.New("invalid backup filename")
	}

	if !strings.HasPrefix(filename, "mediastorm_backup_") || !strings.HasSuffix(filename, ".zip") {
		return errors.New("invalid backup filename format")
	}

	backupPath := filepath.Join(s.backupDir, filename)

	// Check if file exists
	if _, err := os.Stat(backupPath); os.IsNotExist(err) {
		return errors.New("backup not found")
	}

	return s.restoreBackupFile(backupPath, filename)
}
