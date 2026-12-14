package playback

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/mediaresolve"
	"novastream/models"
	"novastream/services/usenetengine"
)

func externalOutputPathMatchesSubmitted(engineType, outputPath, submittedTitle, sourceNZBPath string) bool {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" {
		return false
	}
	// A remote mediastorm engine reports the storage path of the exact job we
	// submitted (job IDs are random and per submission); its release folders are
	// prefixed with an import ID, so release-name matching does not apply.
	if isMediastormEngineType(engineType) {
		return true
	}
	for _, releaseName := range externalFallbackReleaseNames(submittedTitle, sourceNZBPath) {
		if externalPathHasExactRelease(outputPath, releaseName) {
			return true
		}
		if isNZBDavEngineType(engineType) && externalPathHasNZBDavDuplicateRelease(outputPath, releaseName) {
			return true
		}
	}
	return false
}

func isMediastormEngineType(engineType string) bool {
	return strings.EqualFold(strings.TrimSpace(engineType), "mediastorm")
}

func isNZBDavEngineType(engineType string) bool {
	switch strings.ToLower(strings.TrimSpace(engineType)) {
	case "nzbdav", "nzbdavex":
		return true
	default:
		return false
	}
}

func externalPathHasNZBDavDuplicateRelease(rawPath, releaseName string) bool {
	releaseName = strings.TrimSpace(releaseName)
	if releaseName == "" {
		return false
	}
	pathText := strings.TrimSpace(rawPath)
	if parsed, err := url.Parse(pathText); err == nil && parsed.Path != "" {
		pathText = parsed.Path
	}
	if decoded, err := url.PathUnescape(pathText); err == nil {
		pathText = decoded
	}
	for _, segment := range strings.Split(strings.Trim(pathText, "/"), "/") {
		segment = strings.TrimSpace(segment)
		idx := strings.LastIndex(segment, " (")
		if idx <= 0 || !strings.EqualFold(segment[:idx], releaseName) {
			continue
		}
		suffix := segment[idx:]
		if !strings.HasSuffix(suffix, ")") {
			continue
		}
		n, err := strconv.Atoi(suffix[2 : len(suffix)-1])
		if err == nil && n > 0 {
			return true
		}
	}
	return false
}

func externalPathHasExactRelease(rawPath, releaseName string) bool {
	releaseName = strings.TrimSpace(releaseName)
	if releaseName == "" {
		return false
	}
	pathText := strings.TrimSpace(rawPath)
	if parsed, err := url.Parse(pathText); err == nil && parsed.Path != "" {
		pathText = parsed.Path
	}
	if decoded, err := url.PathUnescape(pathText); err == nil {
		pathText = decoded
	}
	pathText = strings.Trim(pathText, "/")
	for _, segment := range strings.Split(pathText, "/") {
		segment = strings.TrimSpace(segment)
		if strings.EqualFold(segment, releaseName) {
			return true
		}
		if strings.EqualFold(externalReleaseName(segment), releaseName) {
			return true
		}
	}
	return false
}

func externalReleaseName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if parsed, err := url.Parse(value); err == nil && parsed.Path != "" {
		value = path.Base(strings.TrimRight(parsed.Path, "/"))
	} else {
		value = path.Base(strings.TrimRight(value, "/"))
	}
	if decoded, err := url.PathUnescape(value); err == nil {
		value = decoded
	}
	value = stripDuplicateReleaseSuffix(value)
	for {
		ext := path.Ext(value)
		if ext == "" {
			break
		}
		lowerExt := strings.ToLower(ext)
		if lowerExt != ".nzb" {
			if _, ok := playableExtensionPriority[lowerExt]; !ok {
				break
			}
		}
		value = strings.TrimSuffix(value, ext)
		value = stripDuplicateReleaseSuffix(value)
	}
	return strings.TrimSpace(value)
}

func (s *Service) rememberExternalJobError(queueID int64, err error) {
	s.externalMu.Lock()
	defer s.externalMu.Unlock()
	if job := s.externalJobs[queueID]; job != nil && err != nil {
		job.LastError = err.Error()
	}
}

// externalAbandonTimeout bounds the engine delete sent for an abandoned job.
const externalAbandonTimeout = 10 * time.Second

// AbandonQueuedJob releases one waiter on an external usenet queue job whose
// caller gave up before it produced a stream (superseded prequeue candidate,
// timeout, error). When no waiter remains and the job is still tracked as
// unfinished, it is dropped locally and deleted on the engine, which cancels
// the import there. Unknown or already-finished queue IDs are a no-op.
func (s *Service) AbandonQueuedJob(queueID int64) {
	if s == nil || queueID <= 0 {
		return
	}
	s.externalMu.Lock()
	job := s.externalJobs[queueID]
	if job == nil {
		s.externalMu.Unlock()
		return
	}
	job.Waiters--
	if job.Waiters > 0 {
		s.externalMu.Unlock()
		return
	}
	if job.ReuseKey != "" && s.externalByKey[job.ReuseKey] == queueID {
		delete(s.externalByKey, job.ReuseKey)
	}
	delete(s.externalJobs, queueID)
	engineSettings, engineJobID, title := job.Engine, job.EngineJobID, job.SubmittedTitle
	s.externalMu.Unlock()

	go s.deleteEngineJob(engineSettings, engineJobID, fmt.Sprintf("abandoned queueID=%d title=%q", queueID, title))
}

// deleteEngineJob cancels/removes a job on an external usenet engine. It runs
// detached from the abandoning caller's (already cancelled) context.
func (s *Service) deleteEngineJob(engineSettings config.UsenetEngineSettings, engineJobID, reason string) {
	if strings.TrimSpace(engineJobID) == "" {
		return
	}
	engine, err := usenetengine.NewFromSettings(engineSettings, s.httpClient)
	if err != nil {
		log.Printf("[playback] external usenet cancel skipped engineJobID=%q engine=%q: %v", engineJobID, engineSettings.Name, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), externalAbandonTimeout)
	defer cancel()
	if err := engine.Delete(ctx, engineJobID); err != nil {
		log.Printf("[playback] external usenet cancel failed engineJobID=%q engine=%q %s: %v", engineJobID, engineSettings.Name, reason, err)
		return
	}
	log.Printf("[playback] external usenet job cancelled engineJobID=%q engine=%q %s", engineJobID, engineSettings.Name, reason)
}

func (s *Service) deleteExternalJob(queueID int64) {
	s.externalMu.Lock()
	if job := s.externalJobs[queueID]; job != nil && job.ReuseKey != "" {
		if existingID := s.externalByKey[job.ReuseKey]; existingID == queueID {
			delete(s.externalByKey, job.ReuseKey)
		}
	}
	delete(s.externalJobs, queueID)
	s.externalMu.Unlock()
}

func externalHealthStatus(status usenetengine.Status) string {
	switch status {
	case usenetengine.StatusQueued:
		return "queued"
	case usenetengine.StatusProcessing:
		return "processing"
	case usenetengine.StatusCompleted:
		return "healthy"
	case usenetengine.StatusFailed:
		return "failed"
	default:
		return "processing"
	}
}

func (s *Service) resolveExternalWebDAVStream(ctx context.Context, engine config.UsenetEngineSettings, outputPath string, hints mediaresolve.SelectionHints) (string, error) {
	streamURL, err := externalWebDAVURL(engine, outputPath)
	if err != nil {
		return "", err
	}
	// A release titled "Foo.S01E01...mkv" gets a job folder whose name ends in
	// ".mkv", so the extension alone can't tell a file from a directory.
	looksPlayable := isExternalPlayableURL(streamURL) && !s.isExternalWebDAVCollection(ctx, engine, streamURL)
	if looksPlayable && !isNonContentMediaPath(streamURL) {
		return streamURL, nil
	}
	if looksPlayable && isNonContentMediaPath(streamURL) {
		return "", fmt.Errorf("external usenet engine selected non-content media path: %s", path.Base(streamURL))
	}

	selected, err := s.findExternalWebDAVMediaFileForHints(ctx, engine, streamURL, hints)
	if err != nil {
		return "", err
	}
	if selected == "" {
		return "", fmt.Errorf("external usenet WebDAV directory contains no playable media files")
	}
	return selected, nil
}

// findExistingExternalUsenetResolution looks for the release already present on
// the engine's WebDAV. It returns an error only when the release exists but has
// no file for the requested episode, so callers fail instead of resubmitting.
func (s *Service) findExistingExternalUsenetResolution(ctx context.Context, engine config.UsenetEngineSettings, candidate models.NZBResult, sourceNZBPath string, hints mediaresolve.SelectionHints) (string, bool, error) {
	if strings.TrimSpace(engine.WebDAVBaseURL) == "" {
		log.Printf("[playback] external usenet existing resolution check skipped engine=%q type=%q fileName=%q reason=%q", engine.Name, engine.Type, sourceNZBPath, "webdavBaseUrl not configured")
		return "", false, nil
	}
	streamURL, ok, err := s.resolveExternalWebDAVFallback(ctx, engine, strings.TrimSpace(candidate.Title), sourceNZBPath, hints)
	if err != nil {
		if errors.Is(err, ErrEpisodeNotInRelease) {
			return "", false, err
		}
		log.Printf("[playback] external usenet existing resolution check failed engine=%q type=%q fileName=%q: %v", engine.Name, engine.Type, sourceNZBPath, err)
		return "", false, nil
	}
	if !ok || strings.TrimSpace(streamURL) == "" {
		log.Printf("[playback] external usenet existing resolution check miss engine=%q type=%q fileName=%q title=%q", engine.Name, engine.Type, sourceNZBPath, strings.TrimSpace(candidate.Title))
		return "", false, nil
	}
	return streamURL, true, nil
}

func (s *Service) resolveExternalWebDAVFallback(ctx context.Context, engine config.UsenetEngineSettings, submittedTitle, sourceNZBPath string, hints mediaresolve.SelectionHints) (string, bool, error) {
	engineType := strings.ToLower(strings.TrimSpace(engine.Type))
	releaseNames := externalFallbackReleaseNames(submittedTitle, sourceNZBPath)
	if len(releaseNames) == 0 {
		return "", false, nil
	}
	basePaths := externalFallbackBasePaths(engine)
	if len(basePaths) == 0 {
		return "", false, nil
	}

	for _, releaseName := range releaseNames {
		for _, basePath := range basePaths {
			for _, candidatePath := range externalExactFallbackPaths(engineType, basePath, releaseName) {
				candidateURL, err := externalWebDAVURL(engine, candidatePath)
				if err != nil {
					return "", true, err
				}
				if isExternalPlayableURL(candidateURL) {
					if ok := s.externalWebDAVURLExists(ctx, engine, candidateURL); ok {
						return candidateURL, true, nil
					}
				}
				selected, err := s.findExternalWebDAVMediaFileForHints(ctx, engine, candidateURL, hints)
				if err != nil {
					if errors.Is(err, ErrEpisodeNotInRelease) {
						return "", true, err
					}
					continue
				}
				if selected == "" {
					continue
				}
				return selected, true, nil
			}
		}
	}

	return "", false, nil
}

func externalFallbackReleaseNames(submittedTitle, sourceNZBPath string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, 4)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if strings.EqualFold(path.Ext(value), ".nzb") {
			value = strings.TrimSuffix(value, path.Ext(value))
		}
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		out = append(out, value)
	}
	add(sourceNZBPath)
	if base := stripDuplicateReleaseSuffix(sourceNZBPath); base != sourceNZBPath {
		add(base)
	}
	add(submittedTitle)
	// Indexer titles sometimes carry the media extension ("Release.mkv"), while
	// externalReleaseName strips it from engine-reported names. Include the bare
	// release name so both sides normalize the same way.
	for _, name := range append([]string(nil), out...) {
		add(externalReleaseName(name))
	}
	return out
}

func externalExactFallbackPaths(engineType, basePath, releaseName string) []string {
	switch strings.ToLower(strings.TrimSpace(engineType)) {
	case "altmount":
		out := []string{path.Join(basePath, releaseName)}
		for ext := range playableExtensionPriority {
			out = append(out, path.Join(basePath, releaseName+ext))
		}
		return out
	default:
		return []string{path.Join(basePath, releaseName)}
	}
}

func stripDuplicateReleaseSuffix(value string) string {
	value = strings.TrimSpace(value)
	ext := path.Ext(value)
	if strings.EqualFold(ext, ".nzb") {
		value = strings.TrimSuffix(value, ext)
	}
	idx := strings.LastIndex(value, "_")
	if idx <= 0 || idx == len(value)-1 {
		return value
	}
	if _, err := strconv.Atoi(value[idx+1:]); err != nil {
		return value
	}
	return value[:idx]
}

func externalFallbackBasePaths(engine config.UsenetEngineSettings) []string {
	engineType := strings.ToLower(strings.TrimSpace(engine.Type))
	switch engineType {
	case "altmount":
		category := strings.TrimSpace(engine.Category)
		if category == "" {
			category = strings.TrimSpace(engine.Config["webdavCategory"])
		}
		if category == "" {
			category = "Default"
		}
		completeDir := strings.Trim(strings.TrimSpace(engine.Config["webdavCompleteDir"]), "/")
		if completeDir == "" {
			completeDir = "complete"
		}
		return []string{"", category, path.Join(category, completeDir), path.Join(completeDir, category)}
	case "decypharr":
		return []string{"", "nzbs"}
	case "nzbdav", "nzbdavex":
		category := strings.TrimSpace(engine.Category)
		if category == "" {
			category = strings.TrimSpace(engine.Config["webdavCategory"])
		}
		out := make([]string, 0, 8)
		if category != "" {
			out = append(out,
				path.Join("completed-symlinks", category),
				path.Join("completed-downloads", category),
				path.Join("content", category),
			)
		} else {
			out = append(out,
				path.Join("completed-symlinks", "uncategorized"),
				path.Join("completed-downloads", "uncategorized"),
				path.Join("content", "uncategorized"),
			)
		}
		out = append(out, "completed-symlinks", "completed-downloads", "content", "")
		if category != "" {
			out = append(out, category)
		}
		return out
	default:
		category := strings.TrimSpace(engine.Category)
		if category == "" {
			category = strings.TrimSpace(engine.Config["webdavCategory"])
		}
		out := []string{""}
		if category != "" {
			out = append(out, category)
		}
		return out
	}
}
