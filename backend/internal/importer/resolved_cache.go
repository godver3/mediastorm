package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/nzbfetch"
)

const resolvedNZBIndexFile = ".resolved_nzbs.json"

// resolvedImporterVersion is stored with every cached import. Version 1 tells
// the archives of a release apart; imports without a version kept only one of
// several, which for a season pack means one episode.
const resolvedImporterVersion = 1

// retryImportAfter is how long an import is reused that lacks an archive which
// may be readable later. Playing the episodes of a pack one after another must
// not import it each time, for example while a provider stays unreachable.
const retryImportAfter = 15 * time.Minute

// packTitleRE matches titles of a season or of several episodes.
var packTitleRE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:s\d{1,2}(?:[^a-z0-9]|$)|s\d{1,2}e\d{1,4}(?:e\d|[ ._]*[-~][ ._]*(?:s\d{1,2})?e?\d{1,3}(?:[^a-z0-9]|$))|\d{1,2}x\d{1,3}[ ._]*-[ ._]*(?:\d{1,2}x)?\d|(?:seasons?|series|staffel|saison|temporada|stagione)[ ._-]*\d{1,2}(?:[^a-z0-9]|$)|complete[ ._-]+(?:season|series|collection))|[(\[]\d{1,4} ?[-~] ?\d{1,4}[)\]]|(?:^|[ ._(\[-])\d{2,4} ?[-~] ?\d{2,4}(?:[ ._)\]]|$)|[^a-z0-9]batch(?:[^a-z0-9]|$)`)

// spacedEpisodeRE matches an episode code with a gap, as in S01.E05.
var spacedEpisodeRE = regexp.MustCompile(`(?i)(s\d{1,2})[ ._-]+(?:ep?|episode)[ ._]?(\d)`)

type ResolvedNZBSource struct {
	DownloadURL string
	Title       string
	Indexer     string
	FileSize    int64
}

type ResolvedNZBEntry struct {
	Key             string `json:"key"`
	NZBHash         string `json:"nzbHash"`
	DownloadURLHash string `json:"downloadUrlHash,omitempty"`
	FileName        string `json:"fileName,omitempty"`
	Title           string `json:"title,omitempty"`
	Indexer         string `json:"indexer,omitempty"`
	StoragePath     string `json:"storagePath"`
	FileSize        int64  `json:"fileSize,omitempty"`
	CreatedAt       int64  `json:"createdAt"`
	LastUsedAt      int64  `json:"lastUsedAt"`
	Hits            int64  `json:"hits"`
	ImporterVersion int    `json:"importerVersion,omitempty"`
	// RetryAt is when to import again an NZB of which an archive could not be
	// read for now, or 0.
	RetryAt int64 `json:"retryAt,omitempty"`
}

func (e *ResolvedNZBEntry) expired() bool {
	return e.RetryAt != 0 && time.Now().Unix() >= e.RetryAt
}

// predatesArchiveSets reports whether the import may lack all but one of the
// release's archives.
func (e *ResolvedNZBEntry) predatesArchiveSets() bool { return e.ImporterVersion < 1 }

// looksLikePack reports whether the release was named as holding several episodes.
func (e *ResolvedNZBEntry) looksLikePack() bool {
	for _, title := range []string{e.Title, e.FileName} {
		if packTitleRE.MatchString(spacedEpisodeRE.ReplaceAllString(title, "${1}e${2}")) {
			return true
		}
	}
	return false
}

type ResolvedNZBListResult struct {
	Items      []ResolvedNZBEntry `json:"items"`
	Page       int                `json:"page"`
	PerPage    int                `json:"perPage"`
	Total      int                `json:"total"`
	TotalPages int                `json:"totalPages"`
}

type resolvedNZBIndex struct {
	Entries map[string]ResolvedNZBEntry `json:"entries"`
}

type resolvedNZBCache struct {
	mu              sync.Mutex
	path            string
	metadataService metadataPathValidator
}

type metadataPathValidator interface {
	RootPath() string
	DirectoryExists(virtualPath string) bool
	FileExists(virtualPath string) bool
	ReadFileMetadata(virtualPath string) (*metapb.FileMetadata, error)
	DeleteDirectory(virtualPath string) error
	DeleteFileMetadata(virtualPath string) error
}

func newResolvedNZBCache(metadataService metadataPathValidator) *resolvedNZBCache {
	if metadataService == nil {
		return nil
	}
	return &resolvedNZBCache{
		path:            filepath.Join(metadataService.RootPath(), resolvedNZBIndexFile),
		metadataService: metadataService,
	}
}

func resolvedNZBHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func resolvedURLHash(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])
}

func (c *resolvedNZBCache) findByNZBHash(ctx context.Context, nzbHash string) (*ResolvedNZBEntry, bool, error) {
	if c == nil || strings.TrimSpace(nzbHash) == "" {
		return nil, false, nil
	}
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	idx, err := c.loadLocked()
	if err != nil {
		return nil, false, err
	}
	entry, ok := idx.Entries[nzbHash]
	if ok && entry.expired() {
		return nil, false, nil // its files stay, they may be playing
	}
	if !ok || !c.entryExists(entry) {
		if ok {
			delete(idx.Entries, nzbHash)
			_ = c.saveLocked(idx)
		}
		return nil, false, nil
	}
	c.touchLocked(idx, entry)
	return &entry, true, nil
}

func (c *resolvedNZBCache) findByDownloadURL(ctx context.Context, downloadURL string) (*ResolvedNZBEntry, bool, error) {
	if c == nil {
		return nil, false, nil
	}
	urlHash := nzbfetch.ReleaseURLHash(downloadURL)
	// Entries written before credential stripping hold the raw-URL hash.
	legacyHash := resolvedURLHash(downloadURL)
	if urlHash == "" {
		return nil, false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	idx, err := c.loadLocked()
	if err != nil {
		return nil, false, err
	}
	var unchecked *ResolvedNZBEntry
	for _, entry := range idx.Entries {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		default:
		}
		if entry.DownloadURLHash != urlHash && entry.DownloadURLHash != legacyHash {
			continue
		}
		if !c.entryExists(entry) {
			delete(idx.Entries, entry.Key)
			_ = c.saveLocked(idx)
			return nil, false, nil
		}
		if entry.expired() || entry.predatesArchiveSets() && (entry.looksLikePack() || c.fileSize(entry) == 0 || c.hasWrongLength(entry)) {
			// Of an old import that is a pack, a folder of files or a wrong file,
			// only the NZB tells whether to import it again, see findResolvedNZB.
			unchecked = &entry
			continue
		}
		c.touchLocked(idx, entry)
		return &entry, true, nil
	}
	return unchecked, false, nil
}

func (c *resolvedNZBCache) put(ctx context.Context, nzbHash string, fileName string, storagePath string, source ResolvedNZBSource) error {
	if c == nil || strings.TrimSpace(nzbHash) == "" || strings.TrimSpace(storagePath) == "" {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	idx, err := c.loadLocked()
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	entry := idx.Entries[nzbHash]
	if entry.CreatedAt == 0 {
		entry.CreatedAt = now
	}
	entry.Key = nzbHash
	entry.NZBHash = nzbHash
	entry.DownloadURLHash = nzbfetch.ReleaseURLHash(source.DownloadURL)
	entry.FileName = strings.TrimSpace(fileName)
	entry.Title = strings.TrimSpace(source.Title)
	entry.Indexer = strings.TrimSpace(source.Indexer)
	entry.StoragePath = normalizeResolvedStoragePath(storagePath)
	entry.FileSize = source.FileSize
	entry.LastUsedAt = now
	entry.ImporterVersion = resolvedImporterVersion
	entry.RetryAt = 0
	idx.Entries[nzbHash] = entry
	return c.saveLocked(idx)
}

func (c *resolvedNZBCache) list(ctx context.Context, filter string, page, perPage int) (*ResolvedNZBListResult, error) {
	if c == nil {
		return &ResolvedNZBListResult{Items: []ResolvedNZBEntry{}, Page: 1, PerPage: 25}, nil
	}
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 25
	}
	if perPage > 100 {
		perPage = 100
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	idx, err := c.loadLocked()
	if err != nil {
		return nil, err
	}
	filter = strings.ToLower(strings.TrimSpace(filter))
	items := make([]ResolvedNZBEntry, 0, len(idx.Entries))
	changed := false
	for key, entry := range idx.Entries {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		if !c.entryExists(entry) {
			delete(idx.Entries, key)
			changed = true
			continue
		}
		if filter != "" && !resolvedEntryMatches(entry, filter) {
			continue
		}
		items = append(items, entry)
	}
	if changed {
		_ = c.saveLocked(idx)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].LastUsedAt > items[j].LastUsedAt
	})

	total := len(items)
	totalPages := 0
	if total > 0 {
		totalPages = (total + perPage - 1) / perPage
	}
	start := (page - 1) * perPage
	if start > total {
		start = total
	}
	end := start + perPage
	if end > total {
		end = total
	}
	return &ResolvedNZBListResult{
		Items:      items[start:end],
		Page:       page,
		PerPage:    perPage,
		Total:      total,
		TotalPages: totalPages,
	}, nil
}

func (c *resolvedNZBCache) delete(ctx context.Context, key string) error {
	if c == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("resolved NZB key is required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	idx, err := c.loadLocked()
	if err != nil {
		return err
	}
	entry, ok := idx.Entries[key]
	if !ok {
		return os.ErrNotExist
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if c.metadataService.DirectoryExists(entry.StoragePath) {
		if err := c.metadataService.DeleteDirectory(entry.StoragePath); err != nil {
			return err
		}
	} else if c.metadataService.FileExists(entry.StoragePath) {
		if err := c.metadataService.DeleteFileMetadata(entry.StoragePath); err != nil {
			return err
		}
	}
	delete(idx.Entries, key)
	return c.saveLocked(idx)
}

func (c *resolvedNZBCache) clear() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	idx, err := c.loadLocked()
	if err != nil {
		return err
	}
	idx.Entries = make(map[string]ResolvedNZBEntry)
	return c.saveLocked(idx)
}

// confirm marks an import of an older importer as one the current importer would
// not do differently, so that it is not checked again.
func (c *resolvedNZBCache) confirm(key string) {
	c.change(key, func(entry *ResolvedNZBEntry) { entry.ImporterVersion = resolvedImporterVersion })
}

// keepUntil lets an import be reused up to a point in time only.
func (c *resolvedNZBCache) keepUntil(key string, until time.Time) {
	c.change(key, func(entry *ResolvedNZBEntry) { entry.RetryAt = until.Unix() })
}

func (c *resolvedNZBCache) change(key string, change func(*ResolvedNZBEntry)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	idx, err := c.loadLocked()
	if err != nil {
		return
	}
	if entry, ok := idx.Entries[key]; ok {
		change(&entry)
		idx.Entries[key] = entry
		_ = c.saveLocked(idx)
	}
}

func (c *resolvedNZBCache) touchLocked(idx *resolvedNZBIndex, entry ResolvedNZBEntry) {
	entry.LastUsedAt = time.Now().Unix()
	entry.Hits++
	idx.Entries[entry.Key] = entry
	_ = c.saveLocked(idx)
}

func (c *resolvedNZBCache) loadLocked() (*resolvedNZBIndex, error) {
	data, err := os.ReadFile(c.path)
	if err != nil {
		if os.IsNotExist(err) {
			return &resolvedNZBIndex{Entries: map[string]ResolvedNZBEntry{}}, nil
		}
		return nil, err
	}
	var idx resolvedNZBIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, err
	}
	if idx.Entries == nil {
		idx.Entries = map[string]ResolvedNZBEntry{}
	}
	return &idx, nil
}

func (c *resolvedNZBCache) saveLocked(idx *resolvedNZBIndex) error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

func (c *resolvedNZBCache) entryExists(entry ResolvedNZBEntry) bool {
	storagePath := normalizeResolvedStoragePath(entry.StoragePath)
	if storagePath == "" || isNonContentArchivePath(storagePath) {
		return false
	}
	return c.metadataService.DirectoryExists(storagePath) || c.metadataService.FileExists(storagePath)
}

// fileSize returns the size of an import that is a single file, otherwise 0.
func (c *resolvedNZBCache) fileSize(entry ResolvedNZBEntry) int64 {
	meta, err := c.metadataService.ReadFileMetadata(normalizeResolvedStoragePath(entry.StoragePath))
	if err != nil || meta == nil {
		return 0
	}
	return meta.FileSize
}

// hasWrongLength reports whether an import is a single file whose articles do
// not add up to its size. Older importers left such files behind for archives
// inside archives.
func (c *resolvedNZBCache) hasWrongLength(entry ResolvedNZBEntry) bool {
	meta, err := c.metadataService.ReadFileMetadata(normalizeResolvedStoragePath(entry.StoragePath))
	if err != nil || meta == nil || len(meta.SegmentData) == 0 || meta.Encryption != metapb.Encryption_NONE {
		return false
	}
	var length int64
	for _, segment := range meta.SegmentData {
		length += segment.EndOffset - segment.StartOffset + 1
	}
	return length != meta.FileSize
}

func resolvedEntryMatches(entry ResolvedNZBEntry, filter string) bool {
	for _, value := range []string{entry.FileName, entry.Title, entry.Indexer, entry.StoragePath, entry.NZBHash} {
		if strings.Contains(strings.ToLower(value), filter) {
			return true
		}
	}
	return false
}

func normalizeResolvedStoragePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return filepath.ToSlash(filepath.Clean(path))
}
