package playback

import (
	"encoding/json"
	"fmt"
	"log"
	"path"
	"strconv"
	"strings"

	"novastream/internal/database"
	"novastream/internal/mediaresolve"
	"novastream/models"
)

func (s *Service) validateResolvedMediaFile(finalPath, storagePath string, candidate models.NZBResult) error {
	if s.metadataSvc == nil {
		return nil
	}
	selectedSize := s.fileSizeForPath(finalPath)
	if selectedSize <= 0 {
		return nil
	}

	expectedSize := expectedPerFileSize(candidate)
	if expectedSize <= 0 {
		return nil
	}

	if selectedSize < suspiciousSelectedMediaMaxSize &&
		expectedSize >= suspiciousSelectedMediaMinAdvertisedSize &&
		selectedSize*suspiciousSelectedMediaRatioDivisor < expectedSize {
		log.Printf("[playback] rejected suspiciously small media selection finalPath=%q storagePath=%q selectedSize=%d expectedSize=%d title=%q",
			finalPath, storagePath, selectedSize, expectedSize, candidate.Title)
		return fmt.Errorf("resolved media file appears to be a short sample: %s (%d MB selected from %d MB release)",
			path.Base(finalPath), selectedSize/(1024*1024), expectedSize/(1024*1024))
	}

	return nil
}

func (s *Service) fileSizeForPath(filePath string) int64 {
	if s.metadataSvc == nil || strings.TrimSpace(filePath) == "" {
		return 0
	}
	meta, err := s.metadataSvc.GetFileMetadata(filePath)
	if err != nil {
		log.Printf("[playback] failed to read metadata for selected media file %q: %v", filePath, err)
		return 0
	}
	if meta == nil {
		return 0
	}
	return meta.GetFileSize()
}

func expectedPerFileSize(candidate models.NZBResult) int64 {
	if candidate.SizeBytes <= 0 {
		return 0
	}
	if candidate.SizePerFile {
		return candidate.SizeBytes
	}
	if candidate.EpisodeCount > 1 {
		return 0
	}
	if isEpisodeSpecificRelease(candidate) {
		return candidate.SizeBytes
	}
	return 0
}

func isEpisodeSpecificRelease(candidate models.NZBResult) bool {
	title := strings.ToLower(strings.TrimSpace(candidate.Title))
	if title == "" {
		return false
	}
	if candidate.Attributes != nil {
		if code := strings.ToLower(strings.TrimSpace(candidate.Attributes["targetEpisodeCode"])); code != "" && strings.Contains(title, strings.ToLower(code)) {
			return true
		}
		if season, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetSeason"])); season > 0 {
			if episode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetEpisode"])); episode > 0 {
				if strings.Contains(title, fmt.Sprintf("s%02de%02d", season, episode)) {
					return true
				}
			}
		}
	}
	return episodeSpecificReleasePattern.MatchString(title)
}

// buildSelectionHintsFromCandidate extracts selection hints from an NZBResult for file matching.
// This enables episode matching (S01E01) when selecting files from multi-file NZBs.
func buildSelectionHintsFromCandidate(candidate models.NZBResult, directory string) mediaresolve.SelectionHints {
	hints := mediaresolve.SelectionHints{
		ReleaseTitle: candidate.Title,
		QueueName:    candidate.GUID,
		Directory:    directory,
	}

	if candidate.Attributes != nil {
		hints.MappedSeason = candidate.Attributes["episodeMappingSource"] != ""
		hints.AlternateEpisodes = mediaresolve.ReadEpisodeAliases(candidate.Attributes["episodeSelectionAliases"])
		if code := strings.TrimSpace(candidate.Attributes["targetEpisodeCode"]); code != "" {
			hints.TargetEpisodeCode = code
		}
		if season, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetSeason"])); season > 0 {
			hints.TargetSeason = season
		}
		if episode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetEpisode"])); episode > 0 {
			hints.TargetEpisode = episode
		}
		if absoluteEpisode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["absoluteEpisodeNumber"])); absoluteEpisode > 0 {
			hints.AbsoluteEpisodeNumber = absoluteEpisode
		} else if absoluteEpisode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetAbsoluteEpisode"])); absoluteEpisode > 0 {
			hints.AbsoluteEpisodeNumber = absoluteEpisode
		}
		// Build episode code if we have season/episode but no code
		if hints.TargetEpisodeCode == "" && hints.TargetSeason > 0 && hints.TargetEpisode > 0 {
			hints.TargetEpisodeCode = fmt.Sprintf("S%02dE%02d", hints.TargetSeason, hints.TargetEpisode)
		}
		// Daily show detection
		if isDaily := strings.TrimSpace(candidate.Attributes["isDaily"]); isDaily == "true" {
			hints.IsDaily = true
		}
		// Air date for daily shows
		if airDate := strings.TrimSpace(candidate.Attributes["targetAirDate"]); airDate != "" {
			hints.TargetAirDate = airDate
		}
	}

	return hints
}

// hasExplicitEpisodeTarget reports whether hints name a specific episode, in
// which case file selection must match it rather than fall back to any file.
func hasExplicitEpisodeTarget(hints mediaresolve.SelectionHints) bool {
	return (hints.TargetSeason > 0 && hints.TargetEpisode > 0) ||
		strings.TrimSpace(hints.TargetEpisodeCode) != "" ||
		hints.AbsoluteEpisodeNumber > 0 ||
		(hints.IsDaily && strings.TrimSpace(hints.TargetAirDate) != "")
}

// findBestMediaFile recursively scans a directory for the best playable media file
func (s *Service) findBestMediaFile(dirPath string, hints mediaresolve.SelectionHints) (string, error) {
	var candidates []mediaFileCandidate
	var resolverCandidates []mediaresolve.Candidate
	bestIdx := -1
	// Non-playable names seen, so a "no playable media" failure says what the
	// import actually holds (e.g. unextracted .r00 volumes) in remote logs.
	var skippedSample []string
	skippedTotal := 0

	var scan func(currentPath string, depth int) error
	scan = func(currentPath string, depth int) error {
		if depth > webDAVScanMaxDepth {
			return nil
		}

		// List files in current directory
		files, err := s.metadataSvc.ListDirectory(currentPath)
		if err != nil {
			log.Printf("[playback] failed to list directory %q: %v", currentPath, err)
			return err
		}

		log.Printf("[playback] scanning directory %q: found %d files", currentPath, len(files))

		// Check each file
		for _, filename := range files {
			ext := strings.ToLower(path.Ext(filename))
			priority, isPlayable := playableExtensionPriority[ext]
			if !isPlayable {
				skippedTotal++
				if len(skippedSample) < 20 {
					skippedSample = append(skippedSample, path.Join(currentPath, filename))
				}
			}

			if isPlayable {
				// Skip sample/extras files early - these should never be selected
				lowerName := strings.ToLower(filename)
				if strings.Contains(lowerName, "sample") || strings.Contains(lowerName, "extras") {
					log.Printf("[playback] skipping sample/extras file: %q", filename)
					continue
				}

				filePath := path.Join(currentPath, filename)
				log.Printf("[playback] found playable file: %q (ext=%s priority=%d)", filePath, ext, priority)

				candidates = append(candidates, mediaFileCandidate{
					path:     filePath,
					priority: priority,
				})
				resolverCandidates = append(resolverCandidates, mediaresolve.Candidate{
					Label:    filePath,
					Priority: priority,
				})
				idx := len(candidates) - 1
				if bestIdx == -1 || candidates[idx].priority < candidates[bestIdx].priority {
					bestIdx = idx
				}
			}
		}

		// Scan subdirectories
		subdirs, err := s.metadataSvc.ListSubdirectories(currentPath)
		if err != nil {
			log.Printf("[playback] failed to list subdirectories in %q: %v", currentPath, err)
			return err
		}

		log.Printf("[playback] scanning directory %q: found %d subdirectories", currentPath, len(subdirs))

		for _, subdir := range subdirs {
			// Skip sample/extras directories - they never contain main content
			lowerDir := strings.ToLower(subdir)
			if lowerDir == "sample" || lowerDir == "samples" || lowerDir == "extras" || lowerDir == "extra" {
				log.Printf("[playback] skipping sample/extras directory: %q", subdir)
				continue
			}

			subdirPath := path.Join(currentPath, subdir)
			if err := scan(subdirPath, depth+1); err != nil {
				log.Printf("[playback] error scanning subdirectory %q: %v", subdirPath, err)
			}
		}

		return nil
	}

	if err := scan(dirPath, 0); err != nil {
		return "", err
	}

	if len(candidates) == 0 {
		if skippedTotal > 0 {
			log.Printf("[playback] no playable media under %q; %d non-playable file(s), first %d: %q", dirPath, skippedTotal, len(skippedSample), skippedSample)
		}
		return "", errNoPlayableMediaFiles
	}

	hasExplicitEpisodeTarget := hasExplicitEpisodeTarget(hints)

	if len(candidates) == 1 && !hasExplicitEpisodeTarget {
		log.Printf("[playback] only playable file found; selecting %q", candidates[0].path)
		return candidates[0].path, nil
	}

	selectorHints := hints
	if strings.TrimSpace(selectorHints.Directory) == "" {
		selectorHints.Directory = dirPath
	}

	selectedIdx, reason := mediaresolve.SelectBestCandidate(resolverCandidates, selectorHints)
	if selectedIdx != -1 {
		if strings.TrimSpace(reason) == "" {
			reason = "heuristic match"
		}
		log.Printf("[playback] selected media candidate %q (%s)", candidates[selectedIdx].path, reason)
		return candidates[selectedIdx].path, nil
	}
	if hasExplicitEpisodeTarget {
		if strings.TrimSpace(reason) == "" {
			reason = "no file matches the requested episode"
		}
		return "", fmt.Errorf("%w: %s", ErrEpisodeNotInRelease, reason)
	}

	if bestIdx != -1 {
		log.Printf("[playback] selector did not find a definitive match; falling back to extension priority candidate %q", candidates[bestIdx].path)
		return candidates[bestIdx].path, nil
	}

	log.Printf("[playback] selector returned no result; defaulting to first candidate %q", candidates[0].path)
	return candidates[0].path, nil
}

func (s *Service) isLikelyDirectory(p string) bool {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return false
	}
	if strings.HasSuffix(trimmed, "/") {
		return true
	}
	base := path.Base(trimmed)
	ext := strings.ToLower(path.Ext(base))
	if ext == "" {
		return true
	}
	if _, ok := playableExtensionPriority[ext]; ok {
		return false
	}
	return true
}

type queueMetadata struct {
	SourceNZBPath   string `json:"sourceNzbPath,omitempty"`
	PreflightHealth string `json:"preflightHealth,omitempty"`
}

func parseQueueMetadata(raw *string) queueMetadata {
	if raw == nil {
		return queueMetadata{}
	}

	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return queueMetadata{}
	}

	var meta queueMetadata
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		log.Printf("[playback] WARN: failed to parse queue metadata %q: %v", trimmed, err)
		return queueMetadata{}
	}

	return meta
}

func queueStatusToHealth(status database.QueueStatus) string {
	switch status {
	case database.QueueStatusPending:
		return "queued"
	case database.QueueStatusProcessing, database.QueueStatusRetrying:
		return "processing"
	case database.QueueStatusCompleted:
		return "healthy"
	case database.QueueStatusFailed:
		return "failed"
	default:
		return strings.TrimSpace(string(status))
	}
}

func (s *Service) buildResolutionFromCompletedItem(queueItem *database.ImportQueueItem, meta queueMetadata) (*models.PlaybackResolution, error) {
	if queueItem == nil {
		return nil, fmt.Errorf("queue item is nil")
	}
	if queueItem.StoragePath == nil || strings.TrimSpace(*queueItem.StoragePath) == "" {
		return nil, fmt.Errorf("completed queue item missing storage path")
	}

	storagePath := strings.TrimSpace(*queueItem.StoragePath)
	finalPath := storagePath
	if s.metadataSvc != nil && s.isLikelyDirectory(storagePath) {
		log.Printf("[playback] storagePath appears to be a directory, scanning for media files: %q", storagePath)
		mediaFile, err := s.findBestMediaFile(storagePath, mediaresolve.SelectionHints{
			ReleaseTitle: meta.SourceNZBPath,
			QueueName:    queueItem.NzbPath,
			Directory:    storagePath,
		})
		if err != nil {
			return nil, fmt.Errorf("directory contains no playable media files: %w", err)
		}

		if mediaFile != "" {
			finalPath = mediaFile
			log.Printf("[playback] found media file in directory: %q", finalPath)
		} else {
			log.Printf("[playback] WARNING: no media file found in directory %q", storagePath)
		}
	}
	if isNonContentMediaPath(finalPath) {
		return nil, fmt.Errorf("resolved media path appears to be a sample/extras file: %s", path.Base(finalPath))
	}
	if err := s.validateResolvedMediaFile(finalPath, storagePath, models.NZBResult{
		Title:     meta.SourceNZBPath,
		SizeBytes: fileSizeFromPtr(queueItem.FileSize),
	}); err != nil {
		return nil, err
	}

	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}

	webdavPath := fmt.Sprintf("%s%s", strings.TrimRight(settings.WebDAV.Prefix, "/"), finalPath)
	fileSize := int64(0)
	if queueItem.FileSize != nil {
		fileSize = *queueItem.FileSize
	}

	health := strings.TrimSpace(meta.PreflightHealth)
	if health == "" {
		health = "healthy"
	}

	resolution := &models.PlaybackResolution{
		QueueID:      queueItem.ID,
		WebDAVPath:   webdavPath,
		HealthStatus: health,
		FileSize:     fileSize,
	}

	if strings.TrimSpace(meta.SourceNZBPath) != "" {
		resolution.SourceNZBPath = strings.TrimSpace(meta.SourceNZBPath)
	}

	return resolution, nil
}
