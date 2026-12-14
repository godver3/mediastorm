package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"novastream/internal/requestsecurity"
	// TMDB can serve WebP bytes from .jpg URLs; register the decoder so the
	// proxy can transcode them instead of failing with a 500.
)

func (h *ImageHandler) ensureGIFFirstFrameCached(sourceURL string) (string, []byte, bool, error) {
	cacheKey := h.cacheKey("gif-first-frame:"+sourceURL, 0, 0)
	cachePath := filepath.Join(h.cacheDir, cacheKey+".png")
	if data, err := os.ReadFile(cachePath); err == nil {
		return cachePath, data, true, nil
	}

	h.mu.Lock()
	if ch, exists := h.inProgress[cacheKey]; exists {
		h.mu.Unlock()
		<-ch
		if data, err := os.ReadFile(cachePath); err == nil {
			return cachePath, data, true, nil
		}
		return cachePath, nil, false, fmt.Errorf("failed to load first frame")
	}
	ch := make(chan struct{})
	h.inProgress[cacheKey] = ch
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.inProgress, cacheKey)
		close(ch)
		h.mu.Unlock()
	}()

	client := *h.httpc
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		if err := validateExternalGIFURL(req.URL.String()); err != nil {
			return err
		}
		return requestsecurity.ValidateOutboundURL(req.Context(), req.URL.String(), nil)
	}
	resp, err := client.Get(sourceURL)
	if err != nil {
		log.Printf("[ImageProxy] GIF first-frame fetch error for %s: %v", requestsecurity.URLForLog(sourceURL), err)
		return cachePath, nil, false, fmt.Errorf("failed to fetch image")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("[ImageProxy] GIF first-frame fetch returned %d for %s", resp.StatusCode, requestsecurity.URLForLog(sourceURL))
		return cachePath, nil, false, fmt.Errorf("image source error")
	}

	gifData, err := readBoundedImage(resp.Body)
	if err != nil {
		return cachePath, nil, false, err
	}
	gifConfig, err := gif.DecodeConfig(bytes.NewReader(gifData))
	if err != nil {
		return cachePath, nil, false, fmt.Errorf("failed to decode GIF")
	}
	if err := validateImageDimensions(gifConfig); err != nil {
		return cachePath, nil, false, err
	}
	firstFrame, err := gif.Decode(bytes.NewReader(gifData))
	if err != nil {
		log.Printf("[ImageProxy] GIF first-frame decode error for %s: %v", requestsecurity.URLForLog(sourceURL), err)
		return cachePath, nil, false, fmt.Errorf("failed to decode GIF")
	}

	tmpPath := cachePath + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		log.Printf("[ImageProxy] GIF first-frame cache create error: %v", err)
		var buf bytes.Buffer
		if encodeErr := png.Encode(&buf, firstFrame); encodeErr != nil {
			return cachePath, nil, false, fmt.Errorf("failed to encode first frame")
		}
		return cachePath, buf.Bytes(), false, nil
	}
	if err := png.Encode(f, firstFrame); err != nil {
		f.Close()
		os.Remove(tmpPath)
		log.Printf("[ImageProxy] GIF first-frame encode error: %v", err)
		return cachePath, nil, false, fmt.Errorf("failed to encode first frame")
	}
	f.Close()
	if err := os.Rename(tmpPath, cachePath); err != nil {
		os.Remove(tmpPath)
		log.Printf("[ImageProxy] GIF first-frame cache rename error: %v", err)
	}
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return cachePath, nil, false, fmt.Errorf("failed to read cached first frame")
	}
	return cachePath, data, false, nil
}

// Warm pre-fills the image proxy cache for a batch of source URLs and resize widths.
func (h *ImageHandler) Warm(w http.ResponseWriter, r *http.Request) {
	var req imageWarmRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}
	if len(req.Images) > 64 {
		req.Images = req.Images[:64]
	}

	response := imageWarmResponse{Results: make([]imageWarmResult, 0, len(req.Images))}
	seen := make(map[string]struct{})
	for _, item := range req.Images {
		sourceURL := strings.TrimSpace(item.URL)
		width := normalizeProxyWidth(item.Width)
		quality := normalizeProxyQuality(item.Quality)
		result := imageWarmResult{URL: sourceURL, Width: width, Quality: quality}
		key := h.cacheKey(sourceURL, width, quality)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}

		if sourceURL == "" {
			result.Error = "url required"
			response.Failed++
			response.Results = append(response.Results, result)
			continue
		}
		if err := validateProxyImageURL(sourceURL); err != nil {
			result.Error = err.Error()
			response.Failed++
			response.Results = append(response.Results, result)
			continue
		}

		_, _, cached, err := h.ensureCached(sourceURL, width, quality)
		if err != nil {
			result.Error = err.Error()
			response.Failed++
		} else if cached {
			result.Cached = true
			response.Cached++
		} else {
			response.Warmed++
		}
		response.Results = append(response.Results, result)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// cacheKey generates a unique cache key for the image
func (h *ImageHandler) cacheKey(url string, width, quality int) string {
	data := fmt.Sprintf("%s|%d|%d", url, width, quality)
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:16]) // 32 char hex string
}

// Options handles CORS preflight
func (h *ImageHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// ClearCache removes all cached images
func (h *ImageHandler) ClearCache() error {
	entries, err := os.ReadDir(h.cacheDir)
	if err != nil {
		return err
	}

	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() && (strings.HasSuffix(entry.Name(), ".jpg") || strings.HasSuffix(entry.Name(), ".png")) {
			if err := os.Remove(filepath.Join(h.cacheDir, entry.Name())); err != nil {
				errs = append(errs, err)
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("failed to remove %d files", len(errs))
	}
	return nil
}

// Unused imports guard - these are actually used
var _ = jpeg.Encode

var _ = png.Decode

var _ = io.Copy
