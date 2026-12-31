package localmedia

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"novastream/models"
)

func (s *Service) ProbeItemForPlayback(ctx context.Context, item *models.LocalMediaItem) (*models.LocalMediaProbe, error) {
	if item == nil {
		return nil, ErrItemNotFound
	}

	filePath := filepath.Clean(strings.TrimSpace(item.FilePath))
	if filePath == "" || filePath == "." {
		return nil, ErrItemNotFound
	}
	info, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrItemNotFound
		}
		return nil, fmt.Errorf("%w: stat failed: %v", ErrLocalMediaNotPlayable, err)
	}
	if info.IsDir() {
		return nil, ErrItemNotFound
	}

	probe, err := s.probeLocalFileWithError(ctx, filePath, info.Size())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrLocalMediaNotPlayable, err)
	}
	if probe == nil || strings.TrimSpace(probe.VideoCodec) == "" {
		return nil, fmt.Errorf("%w: no video stream found", ErrLocalMediaNotPlayable)
	}
	return probe, nil
}

func (s *Service) DeleteItem(ctx context.Context, itemID string) error {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return ErrItemNotFound
	}

	item, err := s.repo.GetItem(ctx, itemID)
	if err != nil {
		return err
	}
	if item == nil {
		return ErrItemNotFound
	}
	if !item.IsMissing {
		return errors.New("local media item can only be deleted when marked missing")
	}
	if err := s.repo.DeleteItem(ctx, itemID); err != nil {
		return err
	}
	return s.refreshLibrarySummary(ctx, item.LibraryID)
}

func (s *Service) UpdateItemMatch(ctx context.Context, itemID string, input models.LocalMediaMatchInput) (*models.LocalMediaItem, error) {
	s.matchMu.Lock()
	defer s.matchMu.Unlock()
	item, err := s.repo.GetItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrItemNotFound
	}

	item.MatchedTitleID = strings.TrimSpace(input.MatchedTitleID)
	item.MatchedMediaType = strings.TrimSpace(input.MatchedMediaType)
	item.MatchedName = strings.TrimSpace(input.MatchedName)
	item.MatchedYear = input.MatchedYear
	item.Confidence = input.Confidence
	item.MatchStatus = input.MatchStatus
	if item.MatchStatus == "" {
		item.MatchStatus = models.LocalMediaMatchStatusManual
	}
	if item.MatchStatus == models.LocalMediaMatchStatusUnmatched && item.MatchedTitleID == "" {
		item.MatchedMediaType = models.LocalMediaClearedMatch // for the scans, which would match it again
	}
	item.Metadata = input.Metadata
	item.UpdatedAt = time.Now().UTC()

	if err := s.repo.UpsertItem(ctx, item); err != nil {
		return nil, err
	}
	if err := s.refreshLibrarySummary(ctx, item.LibraryID); err != nil {
		return nil, err
	}
	hydrateLocalMediaItemExternalIDs(item)
	return item, nil
}

func (s *Service) refreshLibrarySummary(ctx context.Context, libraryID string) error {
	libraryID = strings.TrimSpace(libraryID)
	if libraryID == "" {
		return nil
	}

	library, err := s.repo.GetLibrary(ctx, libraryID)
	if err != nil {
		return err
	}
	if library == nil {
		return ErrLibraryNotFound
	}
	if library.LastScanStatus == models.LocalMediaScanStatusScanning {
		return nil
	}

	items, err := s.repo.ListAllItemsByLibrary(ctx, libraryID)
	if err != nil {
		return err
	}

	discovered := len(items)
	matched := 0
	lowConfidence := 0
	for _, item := range items {
		switch item.MatchStatus {
		case models.LocalMediaMatchStatusMatched, models.LocalMediaMatchStatusManual:
			matched++
		case models.LocalMediaMatchStatusLowConfidence:
			lowConfidence++
		}
	}

	library.LastScanDiscovered = discovered
	library.LastScanMatched = matched
	library.LastScanLowConf = lowConfidence
	if library.LastScanTotal < discovered {
		library.LastScanTotal = discovered
	}
	library.UpdatedAt = time.Now().UTC()
	return s.repo.UpdateLibrary(ctx, library)
}

// StartScan accepts a library scan and runs it in the background so long-lived
// HTTP clients (admin UI) are not tied to scan duration. Progress and completion
// are exposed via library lastScan* fields.
func (s *Service) StartScan(ctx context.Context, libraryID string) (models.LocalMediaScanSummary, error) {
	library, err := s.beginScan(ctx, libraryID)
	if err != nil {
		return models.LocalMediaScanSummary{}, err
	}

	// Persist scanning status before returning so polls see the job immediately.
	if err := s.markLibraryScanning(ctx, library); err != nil {
		s.finishScan(library.ID)
		return models.LocalMediaScanSummary{}, err
	}

	s.forgetMatchTries(library.ID) // asked for by hand
	libCopy := *library
	go func() {
		if _, err := s.scanLibrary(context.Background(), libCopy, nil); err != nil {
			log.Printf("[localmedia] background scan failed library=%q id=%s: %v", libCopy.Name, libCopy.ID, err)
		}
	}()

	return models.LocalMediaScanSummary{
		Status: string(models.LocalMediaScanStatusScanning),
		Async:  true,
	}, nil
}

// RunScan runs a library scan synchronously and returns the final summary.
// Used by the scheduler and tests that need completion results.
func (s *Service) RunScan(ctx context.Context, libraryID string) (models.LocalMediaScanSummary, error) {
	return s.runScan(ctx, libraryID, nil)
}

// runScan is RunScan. emptied are root folders whose files were seen to be
// deleted: while a root is still that folder, it may be empty.
func (s *Service) runScan(ctx context.Context, libraryID string, emptied map[string]os.FileInfo) (models.LocalMediaScanSummary, error) {
	library, err := s.beginScan(ctx, libraryID)
	if err != nil {
		return models.LocalMediaScanSummary{}, err
	}
	return s.scanLibrary(context.WithoutCancel(ctx), *library, emptied)
}

func (s *Service) beginScan(ctx context.Context, libraryID string) (*models.LocalMediaLibrary, error) {
	library, err := s.repo.GetLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	if library == nil {
		return nil, ErrLibraryNotFound
	}

	s.mu.Lock()
	if state, ok := s.scans[libraryID]; ok && state.inProgress {
		s.mu.Unlock()
		return nil, ErrLibraryScanning
	}
	s.scans[libraryID] = scanState{inProgress: true, startedAt: time.Now().UTC()}
	s.mu.Unlock()
	return library, nil
}

func (s *Service) finishScan(libraryID string) {
	s.mu.Lock()
	delete(s.scans, libraryID)
	s.mu.Unlock()
}

func (s *Service) markLibraryScanning(ctx context.Context, library *models.LocalMediaLibrary) error {
	if library == nil {
		return ErrLibraryNotFound
	}
	startedAt := time.Now().UTC()
	library.LastScanStartedAt = &startedAt
	library.LastScanFinishedAt = nil
	library.LastScanStatus = models.LocalMediaScanStatusScanning
	library.LastScanError = ""
	library.LastScanDiscovered = 0
	library.LastScanTotal = 0
	library.LastScanMatched = 0
	library.LastScanLowConf = 0
	library.UpdatedAt = startedAt
	if err := s.repo.UpdateLibrary(ctx, library); err != nil {
		log.Printf("[localmedia] failed to mark scan started library=%q id=%s: %v", library.Name, library.ID, err)
		return err
	}
	return nil
}

func (s *Service) scanLibrary(ctx context.Context, library models.LocalMediaLibrary, emptied map[string]os.FileInfo) (models.LocalMediaScanSummary, error) {
	defer s.finishScan(library.ID)

	log.Printf("[localmedia] scan started library=%q id=%s type=%s root=%q", library.Name, library.ID, library.Type, library.RootPath)
	// Always re-assert scanning state at worker start (idempotent with StartScan pre-mark).
	if err := s.markLibraryScanning(ctx, &library); err != nil {
		// Continue the scan even if the status write failed; discover/match still needs to run.
		// Counters may lag until the next successful progress update.
	}

	scanID := uuid.NewString()
	summary, err := s.discoverAndMatch(ctx, library, scanID, emptied)
	finishedAt := time.Now().UTC()
	library.LastScanFinishedAt = &finishedAt
	library.UpdatedAt = finishedAt
	library.LastScanDiscovered = summary.Discovered
	library.LastScanMatched = summary.Matched
	library.LastScanLowConf = summary.LowConfidence
	if err != nil {
		library.LastScanStatus = models.LocalMediaScanStatusFailed
		library.LastScanError = err.Error()
		if updateErr := s.repo.UpdateLibrary(ctx, &library); updateErr != nil {
			log.Printf("[localmedia] failed to persist failed scan state library=%q id=%s: %v", library.Name, library.ID, updateErr)
		}
		log.Printf("[localmedia] scan failed library=%q id=%s discovered=%d matched=%d low_confidence=%d unmatched=%d err=%v", library.Name, library.ID, summary.Discovered, summary.Matched, summary.LowConfidence, summary.Unmatched, err)
		return summary, err
	}

	if err := s.repo.DeleteItemsNotSeenInScan(ctx, library.ID, scanID); err != nil {
		library.LastScanStatus = models.LocalMediaScanStatusFailed
		library.LastScanError = err.Error()
		if updateErr := s.repo.UpdateLibrary(ctx, &library); updateErr != nil {
			log.Printf("[localmedia] failed to persist failed delete-missing state library=%q id=%s: %v", library.Name, library.ID, updateErr)
		}
		log.Printf("[localmedia] scan failed library=%q id=%s during=delete_missing err=%v", library.Name, library.ID, err)
		return summary, err
	}

	library.LastScanStatus = models.LocalMediaScanStatusComplete
	library.LastScanError = ""
	if err := s.repo.UpdateLibrary(ctx, &library); err != nil {
		log.Printf("[localmedia] failed to persist completed scan state library=%q id=%s: %v", library.Name, library.ID, err)
		return summary, err
	}

	log.Printf("[localmedia] scan completed library=%q id=%s discovered=%d matched=%d low_confidence=%d unmatched=%d", library.Name, library.ID, summary.Discovered, summary.Matched, summary.LowConfidence, summary.Unmatched)
	return summary, nil
}

// checkEmptyRoots fails for a root folder with nothing at all in it although the
// library lists files there. That is what the folder a drive is mounted on looks
// like without the drive: a scan would take every file for deleted, and matches
// made by hand would be lost.
func checkEmptyRoots(emptyRoots []string, existingItems []models.LocalMediaItem) error {
	for _, root := range emptyRoots {
		listed := 0
		for _, item := range existingItems {
			if pathWithinRoot(root, item.FilePath) {
				listed++
			}
		}
		if listed > 0 {
			return fmt.Errorf("library root %s is empty, but the library lists %d files in it; is the media mounted? If it was emptied on purpose, create a folder in it and scan again", root, listed)
		}
	}
	return nil
}

func (s *Service) discoverAndMatch(ctx context.Context, library models.LocalMediaLibrary, scanID string, emptied map[string]os.FileInfo) (models.LocalMediaScanSummary, error) {
	existingItems, err := s.repo.ListAllItemsByLibrary(ctx, library.ID)
	if err != nil {
		return models.LocalMediaScanSummary{}, err
	}
	var candidates, nzbFiles []scanFileCandidate
	var emptyRoots []string
	for index, root := range libraryRoots(library) {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			return models.LocalMediaScanSummary{}, fmt.Errorf("library root unavailable: %s", root)
		}
		found, nzbs, err := collectLibraryFiles(root)
		// Unreadable paths do not matter where there never was a video.
		onlyNZBs := len(nzbs) > 0 && errors.Is(err, errNoReadableVideos) && !slices.ContainsFunc(existingItems, func(item models.LocalMediaItem) bool {
			return !IsNZBFile(item.FilePath) && pathWithinRoot(root, item.FilePath)
		})
		if err != nil && !onlyNZBs {
			return models.LocalMediaScanSummary{}, err
		}
		if len(found) == 0 {
			entries, err := os.ReadDir(root)
			if err != nil {
				return models.LocalMediaScanSummary{}, fmt.Errorf("read library root %s: %w", root, err)
			}
			info, err := os.Stat(root)
			if err != nil {
				return models.LocalMediaScanSummary{}, fmt.Errorf("library root unavailable: %s", root)
			}
			if len(entries) == 0 && !os.SameFile(info, emptied[root]) {
				emptyRoots = append(emptyRoots, root)
			}
		}
		if index > 0 {
			prefix := fmt.Sprintf("@root-%x", sha256.Sum256([]byte(root)))[:19]
			for _, files := range [][]scanFileCandidate{found, nzbs} {
				for i := range files {
					files[i].relativePath = filepath.Join(prefix, files[i].relativePath)
				}
			}
		}
		candidates = append(candidates, found...)
		nzbFiles = append(nzbFiles, nzbs...)
	}
	if err := checkEmptyRoots(emptyRoots, existingItems); err != nil {
		return models.LocalMediaScanSummary{}, err
	}

	s.dropDueRetries(library.ID)
	metadataCache := &scanMetadataCache{details: make(map[string]*models.Title)}
	paths := make([]string, 0, len(candidates)+len(nzbFiles))
	for _, file := range slices.Concat(candidates, nzbFiles) {
		paths = append(paths, file.path)
	}
	detectedByPath := s.detectTitlesForFiles(paths, library.Type)
	videos := &scannedVideos{paths: make(map[videoKey][]string)}
	if len(nzbFiles) > 0 {
		for _, candidate := range candidates {
			if include, _ := shouldIncludeLocalMediaFile(library, candidate.relativePath, candidate.sizeBytes); include {
				videos.add(scannedItem(library, candidate, detectedByPath[candidate.path]))
			}
		}
	}
	candidates = append(candidates, s.prepareNZBFiles(ctx, library, nzbFiles, detectedByPath, existingItems, videos, metadataCache)...)

	videoFiles := make([]scanFileCandidate, 0, len(candidates))
	skippedByTerm := 0
	skippedBySize := 0
	for _, candidate := range candidates {
		include, reason := shouldIncludeLocalMediaFile(library, candidate.relativePath, candidate.sizeBytes)
		if include {
			videoFiles = append(videoFiles, candidate)
			continue
		}
		switch reason {
		case "filter_term":
			skippedByTerm++
		case "min_size":
			skippedBySize++
		}
	}

	library.LastScanTotal = len(videoFiles)
	library.UpdatedAt = time.Now().UTC()
	if err := s.repo.UpdateLibrary(ctx, &library); err != nil {
		log.Printf("[localmedia] failed to persist scan total library=%q id=%s: %v", library.Name, library.ID, err)
	}
	log.Printf("[localmedia] discovered %d candidate files library=%q id=%s included=%d skipped_filter_terms=%d skipped_min_size=%d", len(candidates), library.Name, library.ID, len(videoFiles), skippedByTerm, skippedBySize)

	summary := models.LocalMediaScanSummary{}
	buildErrors := 0
	reusedItems := 0
	deletedExcludedItems := 0
	existingByRelativePath := make(map[string]models.LocalMediaItem, len(existingItems))
	for _, item := range existingItems {
		existingByRelativePath[item.RelativePath] = item
	}

	for _, candidate := range candidates {
		include, _ := shouldIncludeLocalMediaFile(library, candidate.relativePath, candidate.sizeBytes)
		if include {
			continue
		}
		existing, exists := existingByRelativePath[candidate.relativePath]
		if !exists {
			continue
		}
		if err := s.repo.DeleteItem(ctx, existing.ID); err != nil {
			return summary, err
		}
		delete(existingByRelativePath, candidate.relativePath)
		deletedExcludedItems++
	}

	// matchedByHand reports whether a file's item has a match made by hand, or
	// will take over that of its pack.
	matchedByHand := func(index int) bool {
		existing, hasExisting := existingByRelativePath[videoFiles[index].relativePath]
		return existing.MatchStatus == models.LocalMediaMatchStatusManual || !hasExisting && videoFiles[index].manual != nil
	}
	listedByHand := make(map[string]bool)
	for index, candidate := range videoFiles {
		existing, hasExisting := existingByRelativePath[candidate.relativePath]
		detected := detectedByPath[candidate.path]
		if candidate.detected != nil {
			detected = *candidate.detected
		}
		// What an admin matched by hand is never left out, but of a pack's
		// episodes that share such a match one is enough to keep it.
		byHand := matchedByHand(index)
		mayBeCovered := !byHand || listedByHand[candidate.path]
		for next := index + 1; !mayBeCovered && next < len(videoFiles) && videoFiles[next].path == candidate.path; next++ {
			mayBeCovered = matchedByHand(next)
		}
		if mayBeCovered && !byHand && videos.coverNZB(candidate, scannedItem(library, candidate, detected)) {
			videos.leftOut++
			continue
		}
		item, reused, err := s.buildItem(ctx, library, candidate, detected, metadataCache, scanID, existing, hasExisting)
		if err != nil {
			buildErrors++
			if buildErrors <= 10 || buildErrors%100 == 0 {
				log.Printf("[localmedia] item build failed library=%q id=%s file=%q error_count=%d err=%v", library.Name, library.ID, candidate.path, buildErrors, err)
			}
			continue
		}
		// Now by the title it was matched to as well; NZB files come after the videos.
		if mayBeCovered && videos.coverNZB(candidate, item) {
			videos.leftOut++
			continue
		}
		if len(nzbFiles) > 0 {
			listedByHand[candidate.path] = listedByHand[candidate.path] || byHand
			videos.add(item)
		}
		if reused {
			reusedItems++
		}
		summary.Discovered++
		switch item.MatchStatus {
		case models.LocalMediaMatchStatusMatched, models.LocalMediaMatchStatusManual:
			summary.Matched++
		case models.LocalMediaMatchStatusLowConfidence:
			summary.LowConfidence++
		default:
			summary.Unmatched++
		}
		if upsertErr := s.saveScannedItem(ctx, &item, existing, hasExisting); upsertErr != nil {
			log.Printf("[localmedia] item upsert failed library=%q id=%s file=%q err=%v", library.Name, library.ID, candidate.path, upsertErr)
			return summary, upsertErr
		}

		processed := index + 1
		if processed <= 5 || processed%100 == 0 || processed == len(videoFiles) {
			library.LastScanDiscovered = processed
			library.LastScanMatched = summary.Matched
			library.LastScanLowConf = summary.LowConfidence
			library.UpdatedAt = time.Now().UTC()
			if err := s.repo.UpdateLibrary(ctx, &library); err != nil {
				log.Printf("[localmedia] failed to persist scan progress library=%q id=%s processed=%d: %v", library.Name, library.ID, processed, err)
			}
			log.Printf(
				"[localmedia] progress library=%q id=%s processed=%d/%d discovered=%d matched=%d low_confidence=%d unmatched=%d build_errors=%d reused=%d current=%q status=%s confidence=%.2f",
				library.Name,
				library.ID,
				processed,
				len(videoFiles),
				summary.Discovered,
				summary.Matched,
				summary.LowConfidence,
				summary.Unmatched,
				buildErrors,
				reusedItems,
				item.RelativePath,
				item.MatchStatus,
				item.Confidence,
			)
		}
	}

	s.noteFailedTries(library.ID, metadataCache)
	if buildErrors > 0 {
		log.Printf("[localmedia] completed discovery with build errors library=%q id=%s build_errors=%d", library.Name, library.ID, buildErrors)
	}
	if videos.leftOut > 0 {
		log.Printf("[localmedia] left out %d NZB items whose video lies next to them library=%q id=%s", videos.leftOut, library.Name, library.ID)
	}
	if reusedItems > 0 {
		log.Printf("[localmedia] reused %d unchanged items library=%q id=%s", reusedItems, library.Name, library.ID)
	}
	if deletedExcludedItems > 0 {
		log.Printf("[localmedia] removed %d items now excluded by library settings library=%q id=%s", deletedExcludedItems, library.Name, library.ID)
	}
	return summary, nil
}
