package localmedia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/models"
)

// What is done to a single library item, and the library's counts after it.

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
