package playback

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"novastream/config"
	"novastream/internal/nzbfetch"
	"novastream/models"
	"novastream/services/usenetengine"

	"github.com/javi11/nzbparser"
)

func (s *Service) listExternalWebDAVDirectory(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string) ([]webDAVEntry, error) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", ensureTrailingSlash(directoryURL), strings.NewReader(`<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:getcontentlength/><D:resourcetype/></D:prop></D:propfind>`))
	if err != nil {
		return nil, fmt.Errorf("build WebDAV PROPFIND: %w", err)
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	applyExternalWebDAVAuth(req, engine)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list external WebDAV directory: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("external WebDAV PROPFIND returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var multi webDAVMultiStatus
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&multi); err != nil {
		return nil, fmt.Errorf("parse external WebDAV PROPFIND: %w", err)
	}

	baseURL, err := url.Parse(ensureTrailingSlash(directoryURL))
	if err != nil {
		return nil, fmt.Errorf("parse WebDAV directory URL: %w", err)
	}

	entries := make([]webDAVEntry, 0, len(multi.Responses))
	for _, response := range multi.Responses {
		entryURL := resolveWebDAVHref(baseURL, response.Href)
		if entryURL == "" || sameURLPath(entryURL, baseURL.String()) {
			continue
		}
		prop := response.firstOKProp()
		name := strings.TrimSpace(prop.DisplayName)
		if name == "" {
			if parsed, parseErr := url.Parse(entryURL); parseErr == nil {
				name = path.Base(strings.TrimRight(parsed.Path, "/"))
			}
		}
		entries = append(entries, webDAVEntry{
			Name:  name,
			URL:   entryURL,
			Size:  parseInt64String(prop.ContentLength),
			IsDir: prop.ResourceType.Collection != nil || strings.HasSuffix(entryURL, "/"),
		})
	}
	return entries, nil
}

type webDAVMultiStatus struct {
	Responses []webDAVResponse `xml:"response"`
}

type webDAVResponse struct {
	Href     string            `xml:"href"`
	PropStat []webDAVPropStats `xml:"propstat"`
}

type webDAVPropStats struct {
	Status string        `xml:"status"`
	Prop   webDAVXMLProp `xml:"prop"`
}

type webDAVXMLProp struct {
	DisplayName   string             `xml:"displayname"`
	ContentLength string             `xml:"getcontentlength"`
	ResourceType  webDAVResourceType `xml:"resourcetype"`
}

type webDAVResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (r webDAVResponse) firstOKProp() webDAVXMLProp {
	for _, propStat := range r.PropStat {
		if strings.Contains(propStat.Status, " 200 ") || strings.HasPrefix(propStat.Status, "HTTP/1.1 200") || strings.TrimSpace(propStat.Status) == "" {
			return propStat.Prop
		}
	}
	if len(r.PropStat) > 0 {
		return r.PropStat[0].Prop
	}
	return webDAVXMLProp{}
}

func resolveWebDAVHref(baseURL *url.URL, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	ref, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if ref.IsAbs() && isLikelyInternalExternalEngineHost(ref) {
		resolved := *ref
		resolved.Scheme = baseURL.Scheme
		resolved.Host = baseURL.Host

		basePath := strings.TrimRight(baseURL.EscapedPath(), "/")
		refPath := resolved.EscapedPath()
		if basePath != "" && !strings.HasPrefix(strings.TrimRight(refPath, "/")+"/", basePath+"/") {
			relPath := strings.TrimLeft(refPath, "/")
			if unescaped, unescapeErr := url.PathUnescape(relPath); unescapeErr == nil {
				relPath = unescaped
			}
			resolved.Path = joinURLPath(basePath, relPath)
			resolved.RawPath = ""
		}
		return resolved.String()
	}
	resolved := baseURL.ResolveReference(ref)
	return resolved.String()
}

func applyExternalWebDAVAuth(req *http.Request, engine config.UsenetEngineSettings) {
	if req == nil {
		return
	}
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
}

func externalWebDAVAuthHeader(engine config.UsenetEngineSettings) string {
	if engine.WebDAVUsername == "" && engine.WebDAVPassword == "" {
		return ""
	}
	token := base64.StdEncoding.EncodeToString([]byte(engine.WebDAVUsername + ":" + engine.WebDAVPassword))
	return "Authorization: Basic " + token + "\r\n"
}

func sameURLPath(a string, b string) bool {
	au, errA := url.Parse(a)
	bu, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
	}
	return au.Scheme == bu.Scheme && au.Host == bu.Host && strings.TrimRight(au.Path, "/") == strings.TrimRight(bu.Path, "/")
}

func ensureTrailingSlash(rawURL string) string {
	if strings.HasSuffix(rawURL, "/") {
		return rawURL
	}
	return rawURL + "/"
}

func externalMediaPriority(rawURL string) int {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return 999
	}
	return externalMediaPriorityForPath(parsed.Path)
}

func externalMediaPriorityForPath(value string) int {
	if strings.HasSuffix(strings.ToLower(value), ".rclonelink") {
		value = value[:len(value)-len(".rclonelink")]
	}
	if priority, ok := playableExtensionPriority[externalMediaExt(value)]; ok {
		return priority
	}
	return 999
}

func shouldPreferExternalMedia(priority int, size int64, bestPriority int, bestSize int64) bool {
	if bestSize < 0 {
		return true
	}
	if size > 0 && bestSize > 0 && size != bestSize {
		return size > bestSize
	}
	return priority < bestPriority
}

func parseInt64String(value string) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return parsed
}

func externalWebDAVRelativePath(engine config.UsenetEngineSettings, outputPath string) string {
	outputPath = strings.TrimSpace(outputPath)
	prefix := strings.TrimSpace(engine.Config["webdavPathPrefix"])
	if prefix != "" {
		if rel, ok := trimPathPrefix(outputPath, prefix); ok {
			return rel
		}
	}
	for _, prefix := range []string{"/mnt/davex", "/mnt/nzbdav"} {
		if rel, ok := trimPathPrefix(outputPath, prefix); ok {
			return rel
		}
	}
	for _, marker := range []string{"/webdav/", "/completed-symlinks/", "/completed-downloads/", "/content/", "/__all__/", "/nzbs/"} {
		if idx := strings.Index(outputPath, marker); idx >= 0 {
			if marker == "/webdav/" {
				return outputPath[idx+len(marker):]
			}
			return outputPath[idx+1:]
		}
	}
	return strings.TrimLeft(outputPath, "/")
}

func trimPathPrefix(value, prefix string) (string, bool) {
	value = strings.TrimSpace(value)
	prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return value, true
	}
	if value == prefix {
		return "", true
	}
	if strings.HasPrefix(value, prefix+"/") {
		return strings.TrimLeft(strings.TrimPrefix(value, prefix), "/"), true
	}
	return "", false
}

func joinURLPath(basePath, relPath string) string {
	switch {
	case basePath == "" && relPath == "":
		return "/"
	case basePath == "":
		return "/" + relPath
	case relPath == "":
		return basePath
	default:
		return basePath + "/" + relPath
	}
}

func estimateNZBFileSize(nzbBytes []byte) int64 {
	fileSize := int64(0)
	if parsed, parseErr := nzbparser.Parse(bytes.NewReader(nzbBytes)); parseErr == nil && len(parsed.Files) > 0 {
		for _, f := range parsed.Files {
			var size int64
			for _, seg := range f.Segments {
				size += int64(seg.Bytes)
			}
			if size > fileSize {
				fileSize = size
			}
		}
	}
	return fileSize
}

func firstPositiveInt64(values ...int64) int64 {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (s *Service) indexerUserAgent(indexer string) string {
	if s.cfg == nil {
		return ""
	}
	settings, err := s.cfg.Load()
	if err != nil {
		return ""
	}
	return settings.IndexerUserAgent(indexer)
}

func (s *Service) stealthProxyURL(indexer string) string {
	return s.cfg.StealthProxyForIndexer(indexer)
}

func externalUsenetEnabledForCandidate(settings config.Settings, candidate models.NZBResult) bool {
	return externalUsenetEnabledForProfile(settings, strings.TrimSpace(candidate.Attributes["profileId"]))
}

func externalUsenetEnabledForProfile(settings config.Settings, profileID string) bool {
	return len(usenetengine.EnabledEngines(settings, profileID)) > 0
}

func (s *Service) fetchNZB(ctx context.Context, downloadURL string, candidate models.NZBResult) ([]byte, string, error) {
	s.nzbFetchCount.Add(1)
	data, header, err := nzbfetch.Shared.FetchVia(ctx, s.httpClient, s.providerBreaker, downloadURL, candidate, s.indexerUserAgent(candidate.Indexer), s.stealthProxyURL(candidate.Indexer))
	if err != nil {
		return nil, "", err
	}
	return data, deriveFileName(&http.Response{Header: header}, downloadURL, candidate), nil
}

func deriveFileName(resp *http.Response, downloadURL string, candidate models.NZBResult) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if name := parseFileNameFromContentDisposition(cd); name != "" {
			return ensureNZBExtension(name)
		}
	}

	if parsed, err := url.Parse(downloadURL); err == nil {
		base := path.Base(parsed.Path)
		if base != "" && base != "/" {
			return ensureNZBExtension(base)
		}
	}

	if strings.TrimSpace(candidate.Title) != "" {
		safe := strings.Map(func(r rune) rune {
			switch {
			case r == ' ':
				return '.'
			case r >= 'a' && r <= 'z':
				fallthrough
			case r >= 'A' && r <= 'Z':
				fallthrough
			case r >= '0' && r <= '9':
				return r
			case r == '.' || r == '-' || r == '_':
				return r
			default:
				return -1
			}
		}, candidate.Title)
		if safe != "" {
			return ensureNZBExtension(safe)
		}
	}

	return ensureNZBExtension("novastream")
}

func parseFileNameFromContentDisposition(header string) string {
	parts := strings.Split(header, ";")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "filename=") {
			value := strings.TrimPrefix(part, "filename=")
			value = strings.Trim(value, "\"'")
			if value != "" {
				return value
			}
		}
	}
	return ""
}

func ensureNZBExtension(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".nzb") {
		return name
	}
	return name + ".nzb"
}

const webDAVScanMaxDepth = 3

const (
	suspiciousSelectedMediaMinAdvertisedSize = 300 * 1024 * 1024
	suspiciousSelectedMediaMaxSize           = 100 * 1024 * 1024
	suspiciousSelectedMediaRatioDivisor      = 4
)

var playableExtensionPriority = map[string]int{
	".mp4":  0,
	".m4v":  1,
	".mkv":  2,
	".webm": 3,
	".mov":  4,
	".avi":  5,
	".mpg":  6,
	".mpeg": 6,
	".ts":   7,
	".m2ts": 7,
	".mts":  7,
}

type webDAVEntry struct {
	Name  string
	URL   string
	Size  int64
	IsDir bool
}

type mediaFileCandidate struct {
	path     string
	priority int
}

func isNonContentMediaPath(mediaPath string) bool {
	base := strings.ToLower(path.Base(strings.TrimSpace(mediaPath)))
	if base == "" || base == "." || base == "/" {
		return false
	}
	if _, ok := playableExtensionPriority[strings.ToLower(path.Ext(base))]; !ok {
		return false
	}
	return strings.Contains(base, "sample") ||
		strings.Contains(base, "extras") ||
		strings.Contains(base, "trailer") ||
		strings.Contains(base, "featurette") ||
		strings.Contains(base, "bonus") ||
		strings.Contains(base, "promo")
}

func fileSizeFromPtr(size *int64) int64 {
	if size == nil {
		return 0
	}
	return *size
}
