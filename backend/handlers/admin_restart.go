package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// cleanFilenameForMatch removes common filename artifacts for matching against media titles
func cleanFilenameForMatch(name string) string {
	if name == "" {
		return ""
	}
	// Remove known video file extensions only (filepath.Ext misinterprets dots in titles)
	for _, ext := range []string{".mkv", ".mp4", ".avi", ".ts", ".m4v", ".webm", ".mov", ".wmv", ".flv"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			name = name[:len(name)-len(ext)]
			break
		}
	}
	// Replace common separators with spaces
	name = strings.ReplaceAll(name, ".", " ")
	name = strings.ReplaceAll(name, "_", " ")
	name = strings.ReplaceAll(name, "-", " ")
	// Lowercase for comparison
	name = strings.ToLower(name)
	// Remove common quality/codec indicators
	for _, pattern := range []string{"1080p", "720p", "2160p", "4k", "bluray", "webrip", "webdl", "web dl", "hdtv", "x264", "x265", "hevc", "h264", "h265", "aac", "dts", "atmos", "truehd", "remux"} {
		name = strings.ReplaceAll(name, pattern, "")
	}
	// Collapse multiple spaces
	for strings.Contains(name, "  ") {
		name = strings.ReplaceAll(name, "  ", " ")
	}
	return strings.TrimSpace(name)
}

// cleanFilenameForConsolidation creates a key for consolidating duplicate streams
func cleanFilenameForConsolidation(filename string) string {
	if filename == "" {
		return ""
	}
	// Remove file extension
	name := strings.TrimSuffix(filename, filepath.Ext(filename))
	// Lowercase
	return strings.ToLower(name)
}

// formatSeasonEpisode returns a pattern like "s01e01" for matching
func formatSeasonEpisode(season, episode int) string {
	return fmt.Sprintf("s%02de%02d", season, episode)
}

// signalSelf delivers sig to the current process. It is a variable so tests can
// stub it without actually terminating the test runner.
var signalSelf = func(sig os.Signal) error {
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		return err
	}
	return p.Signal(sig)
}

// RestartServer triggers a graceful shutdown of the backend process. When the
// container is run with a restart policy (the bundled docker-compose uses
// "restart: unless-stopped"), Docker brings the process back up automatically.
//
// The shutdown is performed by sending the process the same SIGTERM it already
// handles in main(), so in-flight requests and background workers drain
// cleanly. We respond to the client first, then signal after a short delay so
// the HTTP response is flushed before the server begins tearing down.
func (h *AdminHandler) RestartServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "restarting",
		"message": "Backend is restarting. It will be available again shortly if a restart policy is configured.",
	})

	// Flush the response so the client sees it before the server shuts down.
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	log.Println("🔄 Restart requested via admin API; sending SIGTERM for graceful shutdown")

	go func() {
		// Give the response a moment to reach the client before tearing down.
		time.Sleep(500 * time.Millisecond)
		if err := signalSelf(syscall.SIGTERM); err != nil {
			log.Printf("Restart: failed to signal process for shutdown: %v", err)
		}
	}()
}
