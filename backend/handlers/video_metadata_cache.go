package handlers

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// getCachedMetadata retrieves a cached metadata response if available and not expired
func (h *VideoHandler) getCachedMetadata(path string) *videoMetadataResponse {
	h.metadataCacheMu.RLock()
	defer h.metadataCacheMu.RUnlock()

	entry, exists := h.metadataCache[path]
	if !exists {
		return nil
	}
	if time.Now().After(entry.expiresAt) {
		return nil // Expired, will be cleaned up later
	}
	return entry.response
}

// setCachedMetadata stores a metadata response in the cache
func (h *VideoHandler) setCachedMetadata(path string, response *videoMetadataResponse) {
	h.metadataCacheMu.Lock()
	defer h.metadataCacheMu.Unlock()

	h.metadataCache[path] = &cachedMetadataEntry{
		response:  response,
		expiresAt: time.Now().Add(metadataCacheTTL),
	}
	videoTracef("[video] metadata cached for path: %s (expires in %v)", path, metadataCacheTTL)
}

// runMetadataCacheCleanup periodically removes expired entries from the metadata cache
// to prevent unbounded memory growth
func (h *VideoHandler) runMetadataCacheCleanup() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		h.cleanExpiredMetadataCache()
	}
}

// cleanExpiredMetadataCache removes expired entries from the metadata cache
func (h *VideoHandler) cleanExpiredMetadataCache() {
	h.metadataCacheMu.Lock()
	defer h.metadataCacheMu.Unlock()

	now := time.Now()
	expired := 0
	for path, entry := range h.metadataCache {
		if now.After(entry.expiresAt) {
			delete(h.metadataCache, path)
			expired++
		}
	}

	if expired > 0 {
		videoTracef("[video] metadata cache cleanup: removed %d expired entries, %d remaining", expired, len(h.metadataCache))
	}
}

func (h *VideoHandler) writeCommonHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set(
		"Access-Control-Allow-Headers",
		"Range, Content-Type, Accept, Origin, Authorization, X-API-Key, X-Requested-With",
	)
	w.Header().Set(
		"Access-Control-Expose-Headers",
		"Content-Length, Content-Range, Accept-Ranges, Content-Type, Content-Duration, X-Content-Duration, X-Filename",
	)
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")

	// Add additional headers for better video streaming support
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

// dlnaContentFeatures advertises byte-seek support (OP=01), no transcode
// (CI=0), and the standard streaming flag set: streaming transfer mode,
// background transfer, connection stalling, DLNA v1.5.
const dlnaContentFeatures = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"

// writeDlnaHeaders satisfies the DLNA HTTP serving requirements that strict
// renderers enforce. LG webOS negotiates a stream, then aborts with "file
// cannot be recognized" when the server never echoes transferMode.dlna.org or
// confirms contentFeatures.dlna.org, regardless of codec or container. The
// DIDL-Lite we send already advertises DLNA.ORG_OP=01, so the HTTP responses
// have to agree or the renderer treats the resource as inconsistent.
func writeDlnaHeaders(w http.ResponseWriter, r *http.Request) {
	mode := strings.TrimSpace(r.Header.Get("transferMode.dlna.org"))
	if mode == "" {
		mode = "Streaming"
	}
	// Assign the header map directly: Set would canonicalize these to
	// "Transfermode.dlna.org", and DLNA renderers match the spec casing.
	w.Header()["transferMode.dlna.org"] = []string{mode}
	w.Header()["contentFeatures.dlna.org"] = []string{dlnaContentFeatures}
	w.Header().Set("Accept-Ranges", "bytes")
}

// dlnaMpegTsContentFeatures describes the progressive transport stream. OP=00
// because a live transcode cannot byte-seek, which is consistent with the
// Accept-Ranges: none this arm sends; CI=1 because the stream is transcoded.
const dlnaMpegTsContentFeatures = "DLNA.ORG_PN=AVC_TS_HD_24_AC3_ISO;DLNA.ORG_OP=00;DLNA.ORG_CI=1;DLNA.ORG_FLAGS=01700000000000000000000000000000"

// writeDlnaMpegTsHeaders describes the progressive MPEG-TS transcode to a
// renderer. It cannot reuse writeDlnaHeaders, which advertises byte seeking this
// arm does not support. Omitting contentFeatures entirely is not an option: a
// DLNA 1.0 renderer that asked for it and receives nothing cannot confirm the
// profile and rejects SetAVTransportURI with UPnP 714 "Illegal MIME-type"
// (observed on a Sony BRAVIA KDL-46NX700).
func writeDlnaMpegTsHeaders(w http.ResponseWriter, r *http.Request) {
	if r == nil {
		return
	}
	mode := strings.TrimSpace(r.Header.Get("transferMode.dlna.org"))
	if mode == "" {
		mode = "Streaming"
	}
	// Assign the header map directly: Set would canonicalize the keys to
	// "Transfermode.dlna.org", and DLNA renderers match the spec casing.
	w.Header()["transferMode.dlna.org"] = []string{mode}
	w.Header()["contentFeatures.dlna.org"] = []string{dlnaMpegTsContentFeatures}
}

func sanitizeExternalDisplayName(input string) string {
	name := strings.TrimSpace(input)
	if name == "" {
		return ""
	}
	name = strings.ReplaceAll(name, "\r", " ")
	name = strings.ReplaceAll(name, "\n", " ")
	// Avoid path traversal characters inside filename contexts.
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	return strings.TrimSpace(name)
}

func isDebridStreamPath(cleanPath string) bool {
	trimmed := strings.TrimSpace(cleanPath)
	trimmed = strings.TrimPrefix(trimmed, "/")
	trimmed = strings.TrimPrefix(trimmed, "webdav/")
	return strings.HasPrefix(strings.ToLower(trimmed), "debrid/")
}

func inferFilenameFromPath(cleanPath string) string {
	raw := strings.TrimSpace(cleanPath)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if parsed, err := url.Parse(raw); err == nil {
			raw = parsed.Path
		}
	}
	base := path.Base(raw)
	if base == "." || base == "/" || base == "" {
		return ""
	}
	if decoded, err := url.PathUnescape(base); err == nil && strings.TrimSpace(decoded) != "" {
		base = decoded
	}
	return sanitizeExternalDisplayName(base)
}

func normalizeMediaContentType(w http.ResponseWriter, filename, sourcePath string) {
	current := strings.ToLower(strings.TrimSpace(strings.Split(w.Header().Get("Content-Type"), ";")[0]))
	if current != "" && current != "application/force-download" && current != "application/octet-stream" && current != "binary/octet-stream" {
		return
	}

	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(strings.TrimSpace(sourcePath)))
	}
	if ext == "" && (strings.HasPrefix(sourcePath, "http://") || strings.HasPrefix(sourcePath, "https://")) {
		if parsed, err := url.Parse(sourcePath); err == nil {
			ext = strings.ToLower(filepath.Ext(parsed.Path))
		}
	}

	switch ext {
	case ".mkv":
		w.Header().Set("Content-Type", "video/x-matroska")
	case ".mp4", ".m4v", ".mov":
		w.Header().Set("Content-Type", "video/mp4")
	case ".avi":
		w.Header().Set("Content-Type", "video/x-msvideo")
	case ".webm":
		w.Header().Set("Content-Type", "video/webm")
	case ".ts", ".m2ts", ".mts":
		w.Header().Set("Content-Type", "video/mp2t")
	}
}

func buildInlineContentDisposition(filename string) string {
	safe := sanitizeExternalDisplayName(filename)
	if safe == "" {
		safe = "stream"
	}
	quoted := strings.ReplaceAll(safe, `"`, `'`)
	encoded := url.PathEscape(safe)
	return fmt.Sprintf(`inline; filename="%s"; filename*=UTF-8''%s`, quoted, encoded)
}

// isConnectionError checks if the error is a network connection error that indicates
// the client has disconnected or there's a network issue.
func isConnectionError(err error) bool {
	if err == nil {
		return false
	}

	errStr := strings.ToLower(err.Error())

	// Check for common connection error patterns
	connectionErrors := []string{
		"connection reset by peer",
		"broken pipe",
		"connection refused",
		"connection aborted",
		"connection timed out",
		"use of closed network connection",
		"write: connection reset",
		"read: connection reset",
	}

	for _, pattern := range connectionErrors {
		if strings.Contains(errStr, pattern) {
			return true
		}
	}

	// Check for specific error types
	if netErr, ok := err.(net.Error); ok {
		return netErr.Timeout() || !netErr.Temporary()
	}

	// Check for syscall errors
	if sysErr, ok := err.(*os.SyscallError); ok {
		switch sysErr.Err {
		case syscall.EPIPE, syscall.ECONNRESET, syscall.ECONNABORTED:
			return true
		}
	}

	return false
}
