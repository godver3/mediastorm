package playback

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"

	"novastream/config"
	"novastream/internal/mediaresolve"
	"novastream/models"
)

func externalWebDAVURL(engine config.UsenetEngineSettings, outputPath string) (string, error) {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" {
		return "", fmt.Errorf("external usenet engine completed without a stream path")
	}
	if strings.HasPrefix(outputPath, "http://") || strings.HasPrefix(outputPath, "https://") {
		return externalWebDAVAbsoluteURL(engine, outputPath)
	}
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" {
		return "", fmt.Errorf("external usenet engine completed at %q but webdavBaseUrl is not configured", outputPath)
	}
	relative := externalWebDAVRelativePath(engine, outputPath)
	if relative == "" {
		return "", fmt.Errorf("unable to map external usenet output path %q to WebDAV URL", outputPath)
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse webdavBaseUrl: %w", err)
	}
	basePath := strings.TrimRight(baseURL.Path, "/")
	relPath := strings.TrimLeft(relative, "/")
	baseURL.Path = joinURLPath(basePath, relPath)
	baseURL.RawQuery = ""
	baseURL.Fragment = ""
	return baseURL.String(), nil
}

func externalWebDAVAbsoluteURL(engine config.UsenetEngineSettings, outputURL string) (string, error) {
	parsed, err := url.Parse(outputURL)
	if err != nil {
		return "", fmt.Errorf("parse external usenet output URL: %w", err)
	}
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" || !isLikelyInternalExternalEngineHost(parsed) {
		return outputURL, nil
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse webdavBaseUrl: %w", err)
	}
	basePath := strings.TrimRight(baseURL.Path, "/")
	relPath := strings.TrimLeft(parsed.EscapedPath(), "/")
	if unescaped, unescapeErr := url.PathUnescape(relPath); unescapeErr == nil {
		relPath = unescaped
	}
	baseURL.Path = joinURLPath(basePath, relPath)
	baseURL.RawQuery = parsed.RawQuery
	baseURL.Fragment = ""
	return baseURL.String(), nil
}

func isLikelyInternalExternalEngineHost(parsed *url.URL) bool {
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	port := strings.TrimSpace(parsed.Port())
	if host == "localhost" || host == "127.0.0.1" || host == "0.0.0.0" || host == "::1" {
		return port == "" || port == "8080" || port == "3000"
	}
	return false
}

func isExternalPlayableURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	_, ok := playableExtensionPriority[externalMediaExt(parsed.Path)]
	return ok
}

// externalMediaExt returns the lowercased extension of an engine file name,
// ignoring the closing brackets of obfuscated names such as
// "[PRiVATE]-[WtFnZb]-[Show.S02E01.1080p.WEB-DL-NTb.mkv]".
func externalMediaExt(name string) string {
	return strings.ToLower(path.Ext(strings.TrimRight(strings.TrimSpace(name), "])")))
}

func (s *Service) findExternalWebDAVMediaFile(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string, depth int) (string, error) {
	if depth > webDAVScanMaxDepth {
		return "", nil
	}
	entries, err := s.listExternalWebDAVDirectory(ctx, engine, directoryURL)
	if err != nil {
		return "", err
	}

	var bestURL string
	var bestSize int64 = -1
	var bestPriority int = 999

	for _, entry := range entries {
		if entry.URL == "" {
			continue
		}
		if entry.IsDir {
			name := strings.ToLower(strings.Trim(strings.TrimSpace(entry.Name), "/"))
			if name == "sample" || name == "samples" || name == "extras" || name == "extra" {
				continue
			}
			nested, nestedErr := s.findExternalWebDAVMediaFile(ctx, engine, entry.URL, depth+1)
			if nestedErr != nil {
				return "", nestedErr
			}
			if nested == "" {
				continue
			}
			nestedSize := entry.Size
			nestedPriority := externalMediaPriority(nested)
			if shouldPreferExternalMedia(nestedPriority, nestedSize, bestPriority, bestSize) {
				bestURL = nested
				bestSize = nestedSize
				bestPriority = nestedPriority
			}
			continue
		}

		if isExternalRcloneLinkURL(entry.URL) {
			if !isExternalPlayableRcloneLink(entry.URL, entry.Name) || isNonContentMediaPath(entry.URL) {
				continue
			}
			resolved, linkErr := s.resolveExternalRcloneLink(ctx, engine, entry.URL)
			if linkErr != nil {
				return "", linkErr
			}
			if resolved == "" {
				continue
			}
			priority := externalMediaPriorityForPath(firstNonEmpty(entry.Name, entry.URL))
			if shouldPreferExternalMedia(priority, entry.Size, bestPriority, bestSize) {
				bestURL = resolved
				bestSize = entry.Size
				bestPriority = priority
			}
			continue
		}

		if !isExternalPlayableURL(entry.URL) || isNonContentMediaPath(entry.URL) {
			continue
		}
		priority := externalMediaPriority(entry.URL)
		if shouldPreferExternalMedia(priority, entry.Size, bestPriority, bestSize) {
			bestURL = entry.URL
			bestSize = entry.Size
			bestPriority = priority
		}
	}

	return bestURL, nil
}

// externalMediaEntry is a playable file found while walking an external
// engine's WebDAV release directory. Rclone links are resolved lazily so only
// the selected file costs a round-trip.
type externalMediaEntry struct {
	url        string
	label      string
	priority   int
	rcloneLink bool
}

// findExternalWebDAVMediaFileForHints selects the media file for the hinted
// episode inside a release directory. Without an explicit episode target it
// keeps the largest/highest-priority selection of findExternalWebDAVMediaFile.
// A directory with playable files but none for the target episode returns
// ErrEpisodeNotInRelease.
func (s *Service) findExternalWebDAVMediaFileForHints(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string, hints mediaresolve.SelectionHints) (string, error) {
	if !hasExplicitEpisodeTarget(hints) {
		return s.findExternalWebDAVMediaFile(ctx, engine, directoryURL, 0)
	}
	entries, err := s.collectExternalWebDAVMediaEntries(ctx, engine, directoryURL, 0)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", nil
	}
	candidates := make([]mediaresolve.Candidate, len(entries))
	for i, entry := range entries {
		candidates[i] = mediaresolve.Candidate{Label: entry.label, Priority: entry.priority}
	}
	if strings.TrimSpace(hints.Directory) == "" {
		hints.Directory = externalURLPathLabel(directoryURL)
	}
	idx, reason := mediaresolve.SelectBestCandidate(candidates, hints)
	if idx < 0 {
		if strings.TrimSpace(reason) == "" {
			reason = "no file matches the requested episode"
		}
		return "", fmt.Errorf("%w: %s", ErrEpisodeNotInRelease, reason)
	}
	selected := entries[idx]
	log.Printf("[playback] external usenet selected episode file %q (%s)", selected.label, reason)
	if selected.rcloneLink {
		return s.resolveExternalRcloneLink(ctx, engine, selected.url)
	}
	return selected.url, nil
}

func (s *Service) collectExternalWebDAVMediaEntries(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string, depth int) ([]externalMediaEntry, error) {
	if depth > webDAVScanMaxDepth {
		return nil, nil
	}
	entries, err := s.listExternalWebDAVDirectory(ctx, engine, directoryURL)
	if err != nil {
		return nil, err
	}
	var out []externalMediaEntry
	for _, entry := range entries {
		if entry.URL == "" {
			continue
		}
		if entry.IsDir {
			name := strings.ToLower(strings.Trim(strings.TrimSpace(entry.Name), "/"))
			if name == "sample" || name == "samples" || name == "extras" || name == "extra" {
				continue
			}
			nested, nestedErr := s.collectExternalWebDAVMediaEntries(ctx, engine, entry.URL, depth+1)
			if nestedErr != nil {
				return nil, nestedErr
			}
			out = append(out, nested...)
			continue
		}
		if isExternalRcloneLinkURL(entry.URL) {
			if !isExternalPlayableRcloneLink(entry.URL, entry.Name) || isNonContentMediaPath(entry.URL) {
				continue
			}
			label := externalURLPathLabel(entry.URL)
			out = append(out, externalMediaEntry{
				url:        entry.URL,
				label:      strings.TrimSuffix(label, path.Ext(label)),
				priority:   externalMediaPriorityForPath(firstNonEmpty(entry.Name, entry.URL)),
				rcloneLink: true,
			})
			continue
		}
		if !isExternalPlayableURL(entry.URL) || isNonContentMediaPath(entry.URL) {
			continue
		}
		out = append(out, externalMediaEntry{
			url:      entry.URL,
			label:    externalURLPathLabel(entry.URL),
			priority: externalMediaPriority(entry.URL),
		})
	}
	return out, nil
}

// externalURLPathLabel returns the decoded path of a WebDAV URL for episode
// matching (release directory and file names carry the SxxEyy codes).
func externalURLPathLabel(rawURL string) string {
	pathText := strings.TrimSpace(rawURL)
	if parsed, err := url.Parse(pathText); err == nil && parsed.Path != "" {
		pathText = parsed.Path
	}
	if decoded, err := url.PathUnescape(pathText); err == nil {
		pathText = decoded
	}
	return pathText
}

// externalResolutionConflictsWithTargetEpisode reports whether a completed
// external resolution points at a file for a different episode than the one
// the candidate targets (a reused season-pack resolution).
func externalResolutionConflictsWithTargetEpisode(webDAVPath string, candidate models.NZBResult) bool {
	if strings.TrimSpace(webDAVPath) == "" {
		return false
	}
	return resolvedFileConflictsWithTargetEpisode(externalURLPathLabel(webDAVPath), candidate)
}

func (s *Service) resolveExternalRcloneLink(ctx context.Context, engine config.UsenetEngineSettings, linkURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, linkURL, nil)
	if err != nil {
		return "", fmt.Errorf("build external WebDAV rclonelink request: %w", err)
	}
	applyExternalWebDAVAuth(req, engine)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("read external WebDAV rclonelink: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("external WebDAV rclonelink returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", fmt.Errorf("read external WebDAV rclonelink body: %w", err)
	}
	target := strings.Trim(strings.TrimSpace(string(body)), "\x00")
	if target == "" {
		return "", nil
	}
	resolved, err := externalWebDAVURL(engine, target)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

func (s *Service) externalWebDAVURLExists(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return false
	}
	applyExternalWebDAVAuth(req, engine)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return true
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		return false
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Range", "bytes=0-0")
	applyExternalWebDAVAuth(req, engine)
	resp, err = s.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

func isExternalRcloneLinkURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(path.Ext(parsed.Path), ".rclonelink")
}

func isExternalPlayableRcloneLink(rawURL string, name string) bool {
	if isExternalPlayableRcloneLinkName(name) {
		return true
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return isExternalPlayableRcloneLinkName(path.Base(parsed.Path))
}

func isExternalPlayableRcloneLinkName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	lower := strings.ToLower(name)
	if !strings.HasSuffix(lower, ".rclonelink") {
		return false
	}
	mediaName := strings.TrimSuffix(name, name[len(name)-len(".rclonelink"):])
	ext := strings.ToLower(path.Ext(mediaName))
	_, ok := playableExtensionPriority[ext]
	return ok
}

// isExternalWebDAVCollection reports whether rawURL is a WebDAV directory.
// Any error is treated as "not a directory" so callers keep their old path.
func (s *Service) isExternalWebDAVCollection(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) bool {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", strings.TrimRight(rawURL, "/"), strings.NewReader(`<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`))
	if err != nil {
		return false
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	applyExternalWebDAVAuth(req, engine)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	var multi webDAVMultiStatus
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&multi); err != nil {
		return false
	}
	for _, response := range multi.Responses {
		if response.firstOKProp().ResourceType.Collection != nil {
			return true
		}
	}
	return false
}
