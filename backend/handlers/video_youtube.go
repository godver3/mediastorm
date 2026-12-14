package handlers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/ytdlp"
)

func youtubeMediaURLLogSummary(rawURL string) string {
	if strings.TrimSpace(rawURL) == "" {
		return "empty=true"
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "parse_error=true"
	}
	q := parsed.Query()
	fields := []string{
		"host=" + parsed.Hostname(),
		"itag=" + q.Get("itag"),
		"c=" + q.Get("c"),
		"mime=" + q.Get("mime"),
		"clen=" + q.Get("clen"),
		"dur=" + q.Get("dur"),
		"source=" + q.Get("source"),
		"gir=" + q.Get("gir"),
		"rqh=" + q.Get("rqh"),
	}
	if expireRaw := q.Get("expire"); expireRaw != "" {
		if expireUnix, parseErr := strconv.ParseInt(expireRaw, 10, 64); parseErr == nil {
			fields = append(fields, fmt.Sprintf("expireIn=%ds", time.Until(time.Unix(expireUnix, 0)).Round(time.Second)/time.Second))
		} else {
			fields = append(fields, "expire=invalid")
		}
	}
	if q.Get("ip") != "" {
		fields = append(fields, "ip_param=true")
	}
	if q.Get("sig") != "" || q.Get("signature") != "" || q.Get("lsig") != "" || q.Get("spc") != "" {
		fields = append(fields, "signed=true")
	}
	return strings.Join(fields, " ")
}

func sanitizeYouTubeMediaURLsInText(text string) string {
	return googleVideoURLPattern.ReplaceAllStringFunc(text, func(rawURL string) string {
		suffix := ""
		for len(rawURL) > 0 {
			last := rawURL[len(rawURL)-1]
			if last != '.' && last != ',' && last != ';' && last != ':' {
				break
			}
			suffix = string(last) + suffix
			rawURL = rawURL[:len(rawURL)-1]
		}
		return "googlevideo_url{" + youtubeMediaURLLogSummary(rawURL) + "}" + suffix
	})
}

func (h *VideoHandler) extractYouTubeHLSURLs(ctx context.Context, videoPageURL string, allowCookies bool) (youtubeHLSURLs, error) {
	ytdlpPath, err := h.ytdlpPath()
	if err != nil {
		return youtubeHLSURLs{}, err
	}

	extractCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	args := []string{
		"-g",
		"--format", "bestvideo[vcodec^=avc1][height<=1080]+bestaudio[acodec^=mp4a]/bestvideo[height<=1080]+bestaudio",
		"--no-warnings",
		"--no-playlist",
		"--socket-timeout", "10",
		"--retries", "0",
		"--fragment-retries", "0",
	}
	cookiesPath := h.ytdlpCookiesPath()
	proxyURL := h.ytdlpProxyURL()
	usingCookies := allowCookies && cookiesPath != ""
	if usingCookies {
		args = append(args, "--cookies", cookiesPath)
	}
	args = ytdlp.AppendProxyArgs(args, proxyURL)
	args = append(args, videoPageURL)

	cmd := exec.CommandContext(extractCtx, ytdlpPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	started := time.Now()
	log.Printf("[hls-youtube] extracting media urls url=%s ytdlp=%s cookies=%v proxy=%v",
		videoPageURL,
		ytdlpPath,
		usingCookies,
		strings.TrimSpace(proxyURL) != "")
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return youtubeHLSURLs{}, fmt.Errorf("yt-dlp failed after %s: %s", time.Since(started).Round(time.Millisecond), errMsg)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	urls := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
			urls = append(urls, line)
		}
	}
	if len(urls) < 2 {
		return youtubeHLSURLs{}, fmt.Errorf("expected separate video/audio URLs, got %d", len(urls))
	}
	log.Printf("[hls-youtube] extracted media urls url=%s count=%d elapsed=%s video={%s} audio={%s}",
		videoPageURL,
		len(urls),
		time.Since(started).Round(time.Millisecond),
		youtubeMediaURLLogSummary(urls[0]),
		youtubeMediaURLLogSummary(urls[1]))
	return youtubeHLSURLs{videoURL: urls[0], audioURL: urls[1]}, nil
}

func (h *VideoHandler) extractYouTubeCaptionTracks(ctx context.Context, videoPageURL string) ([]youtubeCaptionTrack, error) {
	ytdlpPath, err := h.ytdlpPath()
	if err != nil {
		return nil, err
	}

	extractCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	args := []string{
		"--dump-json",
		"--skip-download",
		"--no-warnings",
		"--no-playlist",
		"--socket-timeout", "10",
		"--retries", "0",
		"--fragment-retries", "0",
	}
	if cookiesPath := h.ytdlpCookiesPath(); cookiesPath != "" {
		args = append(args, "--cookies", cookiesPath)
	}
	args = ytdlp.AppendProxyArgs(args, h.ytdlpProxyURL())
	args = append(args, videoPageURL)

	cmd := exec.CommandContext(extractCtx, ytdlpPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return nil, fmt.Errorf("yt-dlp caption metadata failed: %s", errMsg)
	}

	var metadata struct {
		Subtitles map[string][]struct {
			Ext  string `json:"ext"`
			URL  string `json:"url"`
			Name string `json:"name"`
		} `json:"subtitles"`
		AutomaticCaptions map[string][]struct {
			Ext  string `json:"ext"`
			URL  string `json:"url"`
			Name string `json:"name"`
		} `json:"automatic_captions"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &metadata); err != nil {
		return nil, fmt.Errorf("parse yt-dlp caption metadata: %w", err)
	}

	tracks := make([]youtubeCaptionTrack, 0)
	seenLanguages := make(map[string]bool)
	appendTracks := func(kind string, source map[string][]struct {
		Ext  string `json:"ext"`
		URL  string `json:"url"`
		Name string `json:"name"`
	}) {
		languages := make([]string, 0, len(source))
		for language := range source {
			languages = append(languages, language)
		}
		sort.SliceStable(languages, func(i, j int) bool {
			priority := func(language string) int {
				normalized := strings.ToLower(strings.TrimSpace(language))
				switch {
				case normalized == "en" || normalized == "en-us" || normalized == "en-gb":
					return 0
				case strings.HasPrefix(normalized, "en-"):
					return 1
				case !strings.Contains(normalized, "-"):
					return 2
				default:
					return 3
				}
			}
			if priority(languages[i]) != priority(languages[j]) {
				return priority(languages[i]) < priority(languages[j])
			}
			return languages[i] < languages[j]
		})

		for _, language := range languages {
			if len(tracks) >= 20 {
				return
			}
			normalizedLanguage := strings.TrimSpace(strings.ToLower(language))
			if normalizedLanguage == "" || normalizedLanguage == "live_chat" {
				continue
			}
			if seenLanguages[normalizedLanguage] {
				continue
			}

			var selected *struct {
				Ext  string `json:"ext"`
				URL  string `json:"url"`
				Name string `json:"name"`
			}
			for i := range source[language] {
				format := &source[language][i]
				if strings.TrimSpace(format.URL) == "" {
					continue
				}
				if kind == "automatic" && youtubeCaptionFormatIsTranslated(format.URL) {
					continue
				}
				if strings.EqualFold(format.Ext, "vtt") {
					selected = format
					break
				}
				if selected == nil {
					selected = format
				}
			}
			if selected == nil || strings.TrimSpace(selected.URL) == "" {
				continue
			}

			seenLanguages[normalizedLanguage] = true
			name := strings.TrimSpace(selected.Name)
			label := language
			if name != "" && !strings.EqualFold(name, language) {
				label = fmt.Sprintf("%s - %s", language, name)
			}
			if kind == "automatic" {
				label = fmt.Sprintf("%s (auto)", label)
			}
			proxyURL := "/youtube/captions?captionUrl=" + base64.RawURLEncoding.EncodeToString([]byte(selected.URL))
			tracks = append(tracks, youtubeCaptionTrack{
				ID:       fmt.Sprintf("youtube-%s-%s", kind, normalizedLanguage),
				Label:    label,
				Language: language,
				Name:     name,
				Kind:     kind,
				Ext:      strings.TrimSpace(selected.Ext),
				URL:      proxyURL,
			})
		}
	}

	appendTracks("subtitles", metadata.Subtitles)
	appendTracks("automatic", metadata.AutomaticCaptions)
	return tracks, nil
}

func youtubeCaptionFormatIsTranslated(rawURL string) bool {
	captionURL, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.TrimSpace(captionURL.Query().Get("tlang")) != ""
}

func (h *VideoHandler) ProxyYouTubeCaption(w http.ResponseWriter, r *http.Request) {
	rawCaptionURL := strings.TrimSpace(r.URL.Query().Get("url"))
	encodedCaptionURL := strings.TrimSpace(r.URL.Query().Get("captionUrl"))
	if encodedCaptionURL != "" {
		decodedCaptionURL, err := base64.RawURLEncoding.DecodeString(encodedCaptionURL)
		if err != nil {
			http.Error(w, "invalid captionUrl parameter", http.StatusBadRequest)
			return
		}
		rawCaptionURL = string(decodedCaptionURL)
	}
	if rawCaptionURL == "" {
		http.Error(w, "missing url parameter", http.StatusBadRequest)
		return
	}
	captionURL, err := url.Parse(rawCaptionURL)
	if err != nil || (captionURL.Scheme != "http" && captionURL.Scheme != "https") {
		http.Error(w, "invalid caption url", http.StatusBadRequest)
		return
	}
	host := strings.ToLower(captionURL.Hostname())
	isYouTubeCaptionHost := host == "youtube.com" || strings.HasSuffix(host, ".youtube.com") || host == "googlevideo.com" || strings.HasSuffix(host, ".googlevideo.com")
	if !isYouTubeCaptionHost {
		http.Error(w, "unsupported caption host", http.StatusBadRequest)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, captionURL.String(), nil)
	if err != nil {
		http.Error(w, "invalid caption request", http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[hls-youtube] caption proxy request failed: %v", err)
		http.Error(w, "failed to fetch caption", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		http.Error(w, fmt.Sprintf("caption upstream returned %d", resp.StatusCode), http.StatusBadGateway)
		return
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		log.Printf("[hls-youtube] caption proxy read failed: %v", err)
		http.Error(w, "failed to read caption", http.StatusBadGateway)
		return
	}
	cleaned := cleanYouTubeVTT(body)
	rawSample := youtubeCaptionDebugSample(body)
	cleanedSample := youtubeCaptionDebugSample(cleaned)
	log.Printf("[hls-youtube] caption proxy sample host=%s lang=%q fmt=%q raw=%q cleaned=%q",
		host,
		captionURL.Query().Get("lang"),
		captionURL.Query().Get("fmt"),
		rawSample,
		cleanedSample,
	)

	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	written, err := w.Write(cleaned)
	if err != nil {
		log.Printf("[hls-youtube] caption proxy write failed: %v", err)
	}
	log.Printf("[hls-youtube] caption proxy served %d bytes for host=%s raw=%d", written, host, len(body))
}

func cleanYouTubeVTT(body []byte) []byte {
	lines := strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" ||
			strings.HasPrefix(trimmed, "WEBVTT") ||
			strings.HasPrefix(trimmed, "NOTE") ||
			strings.HasPrefix(trimmed, "STYLE") ||
			strings.HasPrefix(trimmed, "REGION") ||
			strings.Contains(trimmed, "-->") {
			continue
		}

		cleaned := youtubeVTTInlineTimestampPattern.ReplaceAllString(line, "")
		cleaned = youtubeVTTInlineTagPattern.ReplaceAllString(cleaned, "")
		cleaned = html.UnescapeString(cleaned)
		cleaned = youtubeVTTWhitespacePattern.ReplaceAllString(cleaned, " ")
		lines[i] = strings.TrimSpace(cleaned)
	}
	return normalizeYouTubeVTTCues(lines)
}
