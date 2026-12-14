package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"
)

// HandleOptions handles CORS preflight requests
func (h *VideoHandler) HandleOptions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set(
		"Access-Control-Allow-Headers",
		"Range, Content-Type, Accept, Origin, Authorization, X-API-Key, X-Requested-With",
	)
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges, Content-Type, X-Filename")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	w.WriteHeader(http.StatusOK)
}

// parseByteRange parses a Range header like "bytes=100-200" into start and end offsets.
// Returns (start, end, true) on success. Both open-ended ranges (bytes=100-) and
// suffix ranges (bytes=-500) return false — only bounded ranges are supported.
func parseByteRange(rangeHeader string) (int64, int64, bool) {
	rangeHeader = strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(rangeHeader, "bytes=")
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, false
	}
	startStr := strings.TrimSpace(spec[:dash])
	endStr := strings.TrimSpace(spec[dash+1:])
	if startStr == "" || endStr == "" {
		return 0, 0, false // open-ended or suffix range
	}
	start, err1 := strconv.ParseInt(startStr, 10, 64)
	end, err2 := strconv.ParseInt(endStr, 10, 64)
	if err1 != nil || err2 != nil || end < start {
		return 0, 0, false
	}
	return start, end, true
}

func isClientGone(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		if netErr.Err != nil {
			if errors.Is(netErr.Err, syscall.EPIPE) || errors.Is(netErr.Err, syscall.ECONNRESET) || errors.Is(netErr.Err, os.ErrClosed) {
				return true
			}
		}
	}
	if strings.Contains(strings.ToLower(err.Error()), "broken pipe") || strings.Contains(strings.ToLower(err.Error()), "connection reset") {
		return true
	}
	return false
}

// transmuxContainer selects the muxer used for a transmuxed response. The zero
// value is the fragmented MP4 output every current caller expects.
type transmuxContainer int

const (
	// outputFmp4 is the fragmented MP4 stream consumed by the apps and browsers.
	outputFmp4 transmuxContainer = iota
	// outputMpegTs is a 188-byte MPEG-TS stream for legacy DLNA renderers that
	// accept neither Matroska, MP4 nor HLS. Declaring it as video/mpeg (rather
	// than video/vnd.dlna.mpeg-tts, which implies 192-byte timestamped packets)
	// is what pre-2012 renderers actually play.
	outputMpegTs
)

func (c transmuxContainer) contentType() string {
	if c == outputMpegTs {
		return "video/mpeg"
	}
	return "video/mp4"
}

// dlnaStreamProfile is the ?dlnaProfile= request value. It names a renderer
// family rather than a codec so the server owns the exact ffmpeg recipe.
type dlnaStreamProfile string

const (
	// dlnaProfileNone leaves streaming behaviour untouched.
	dlnaProfileNone dlnaStreamProfile = ""
	// dlnaProfileAVCTS is H.264 + AC3 in MPEG-TS (DLNA AVC_TS_HD_24_AC3_ISO).
	dlnaProfileAVCTS dlnaStreamProfile = "avc-ts"
)

// parseDLNAStreamProfile accepts the known profile names case-insensitively and
// maps anything else to dlnaProfileNone, so an unknown value never changes the
// behaviour a normal client sees.
func parseDLNAStreamProfile(raw string) dlnaStreamProfile {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(dlnaProfileAVCTS):
		return dlnaProfileAVCTS
	default:
		return dlnaProfileNone
	}
}

func dlnaStreamProfileFromRequest(r *http.Request) dlnaStreamProfile {
	if r == nil || r.URL == nil {
		return dlnaProfileNone
	}
	return parseDLNAStreamProfile(r.URL.Query().Get("dlnaProfile"))
}

func (p dlnaStreamProfile) container() transmuxContainer {
	if p == dlnaProfileAVCTS {
		return outputMpegTs
	}
	return outputFmp4
}

func (h *VideoHandler) shouldTransmux(r *http.Request, cleanPath, ext string) (bool, bool, string) {
	query := r.URL.Query()
	format := strings.ToLower(strings.TrimSpace(query.Get("format")))
	target := strings.ToLower(strings.TrimSpace(query.Get("target")))
	manualFlag := strings.ToLower(strings.TrimSpace(query.Get("transmux")))
	dvFlag := strings.ToLower(strings.TrimSpace(query.Get("dv"))) == "true"

	// A legacy DLNA renderer needs a full H.264/AC3 MPEG-TS transcode whatever
	// the source container is, so the profile overrides every other heuristic —
	// including Dolby Vision, which these SDR panels cannot display.
	if parseDLNAStreamProfile(query.Get("dlnaProfile")) == dlnaProfileAVCTS {
		log.Printf("[video] DLNA avc-ts transcode requested for path=%q", cleanPath)
		return true, true, "dlna avc-ts profile"
	}

	// Check for Dolby Vision flag - MUST transmux to preserve DV metadata
	if dvFlag {
		log.Printf("[video] Dolby Vision transmux requested for path=%q", cleanPath)
		return true, true, "dolby vision requested"
	}

	// Check for explicit disable flags first
	if manualFlag == "0" || manualFlag == "false" || manualFlag == "no" || manualFlag == "off" || manualFlag == "skip" {
		return false, false, "manual disable"
	}

	override := manualFlag == "force" || manualFlag == "1" || manualFlag == "true" || manualFlag == "yes"

	if !h.transmux && !override {
		return false, override, "transmux disabled"
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false, override, "unsupported method"
	}

	ext = strings.ToLower(strings.TrimSpace(ext))

	// Never transmux when the source is already a browser-friendly MP4 unless forced
	if ext == ".mp4" || ext == ".m4v" {
		if override {
			return true, override, "override mp4"
		}

		if target == "web" || target == "browser" {
			needs, reason := h.mp4NeedsTransmux(r.Context(), cleanPath)
			if needs {
				return true, override, reason
			}
			if reason != "" && reason != "mp4 codec browser-compatible" {
			}
		}

		return false, override, "already mp4"
	}

	// Explicit overrides
	if manualFlag == "1" || manualFlag == "true" || manualFlag == "yes" || manualFlag == "force" {
		return true, override, "manual flag"
	}
	if format == "mp4" || target == "web" || target == "browser" {
		return true, override, "target mp4"
	}

	// Heuristics based on known container extensions
	if ext == "" {
		if override {
			return true, override, "override without ext"
		}
		return false, override, "unknown ext"
	}
	if _, ok := transmuxableExtensions[ext]; ok {
		return true, override, "transmuxable ext"
	}

	if override {
		return true, override, "override non-transmuxable"
	}

	return false, override, "non-transmuxable ext"
}

func (h *VideoHandler) mp4NeedsTransmux(ctx context.Context, cleanPath string) (bool, string) {
	if h.ffprobePath == "" {
		return false, "ffprobe unavailable for mp4 compatibility"
	}

	var meta *ffprobeOutput
	if h.streamer != nil {
		if m, err := h.runFFProbeFromProvider(ctx, cleanPath); err == nil && m != nil {
			meta = m
		} else if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("[video] mp4 codec probe via provider failed path=%q: %v", cleanPath, err)
		}
	}

	if meta == nil {
		return false, "mp4 codec probe unavailable"
	}

	stream := selectPrimaryVideoStream(meta)
	if stream == nil {
		return true, "mp4 missing video track"
	}

	codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
	if codec == "" {
		return true, "mp4 codec unknown"
	}

	if shouldForceMp4CodecTransmux(codec) {
		return true, fmt.Sprintf("mp4 codec %s requires transmux", codec)
	}

	return false, "mp4 codec browser-compatible"
}

func shouldForceMp4CodecTransmux(codec string) bool {
	normalized := strings.ToLower(strings.TrimSpace(codec))
	if normalized == "" {
		return true
	}
	if _, ok := browserFriendlyMp4VideoCodecs[normalized]; ok {
		return false
	}
	if strings.HasPrefix(normalized, "h264") || strings.HasPrefix(normalized, "avc") {
		return false
	}
	return true
}

// detectContainerExt attempts to determine a known container extension from an obfuscated filename
// such as "file.mkv_yEnc_..." by searching for known extensions within the name.
func detectContainerExt(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return ""
	}
	// Direct suffix fast-path
	if ext := strings.ToLower(strings.TrimSpace(path.Ext(lower))); ext != "" {
		// If the direct ext is clearly a known container, return it
		switch ext {
		case ".mp4", ".m4v", ".webm", ".mkv", ".ts", ".m2ts", ".mts", ".avi", ".mpg", ".mpeg", ".m3u8":
			return ext
		}
	}

	// Fallback: scan for known container markers inside the name
	known := []string{".mp4", ".m4v", ".webm", ".mkv", ".ts", ".m2ts", ".mts", ".avi", ".mpg", ".mpeg", ".m3u8"}
	for _, ext := range known {
		if strings.HasSuffix(lower, ext) {
			return ext
		}
		if strings.Contains(lower, ext+"_") || strings.Contains(lower, ext+".") || strings.Contains(lower, ext+"-") {
			return ext
		}
	}
	// Give up: return the naive extension
	return strings.ToLower(strings.TrimSpace(path.Ext(lower)))
}
