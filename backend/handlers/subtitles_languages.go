package handlers

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"

	langutil "novastream/utils/language"

	xtextlanguage "golang.org/x/text/language"
)

func (h *SubtitlesHandler) translationEnabled() bool {
	if h.configManager == nil {
		return true
	}
	settings, err := h.configManager.Load()
	if err != nil {
		log.Printf("[subtitles] failed to load settings for translation toggle: %v", err)
		return true
	}
	return settings.Subtitles.EnableTranslatedSubs
}

var legacyLanguageAliasToISO639_2 = map[string]string{
	"fre": "fra",
	"ger": "deu",
	"dut": "nld",
	"chi": "zho",
	"cze": "ces",
	"gre": "ell",
	"rum": "ron",
}

func normalizeTranslationLanguageCode(raw string) string {
	code := strings.ToLower(strings.TrimSpace(raw))
	if code == "" {
		return ""
	}
	if code == "auto" {
		return "auto"
	}

	// Convert names/flags to canonical ISO-639-2/3 where possible.
	if normalized := langutil.NormalizeToCode(code); normalized != "" {
		code = normalized
	}
	if canonical, ok := legacyLanguageAliasToISO639_2[code]; ok {
		code = canonical
	}

	tag, err := xtextlanguage.Parse(code)
	if err != nil {
		return ""
	}
	base, _ := tag.Base()
	if strings.EqualFold(base.String(), "und") {
		return ""
	}
	return strings.ToLower(base.String())
}

func appendTokenQuery(rawURL, token string) string {
	if token == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	if q.Get("token") == "" {
		q.Set("token", token)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (h *SubtitlesHandler) resolveSubtitleSourceURL(r *http.Request, sourceURL string) (string, error) {
	internalBase := internalLoopbackBaseURL(r)

	// Relative URLs are resolved against this API host.
	if strings.HasPrefix(sourceURL, "/") {
		return internalBase + sourceURL, nil
	}

	parsed, err := url.Parse(sourceURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid sourceUrl")
	}

	parsedPort := parsed.Port()
	reqHost := strings.TrimSpace(r.Host)
	reqHostName := reqHost
	reqPort := ""
	if h, p, err := net.SplitHostPort(reqHost); err == nil {
		reqHostName = h
		reqPort = p
	}

	parsedHostName := parsed.Hostname()
	if reqPort == "" {
		// No explicit request port, infer defaults for strict match checks.
		if parsed.Scheme == "https" {
			reqPort = "443"
		} else {
			reqPort = "80"
		}
	}
	if parsedPort == "" {
		if parsed.Scheme == "https" {
			parsedPort = "443"
		} else {
			parsedPort = "80"
		}
	}

	// SSRF guardrail: absolute URLs must stay on this API host + port.
	if !strings.EqualFold(parsedHostName, reqHostName) || parsedPort != reqPort {
		return "", fmt.Errorf("sourceUrl host must match API host")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("unsupported sourceUrl scheme")
	}

	parsed.Host = strings.TrimPrefix(internalBase, "http://")
	parsed.Host = strings.TrimPrefix(parsed.Host, "https://")
	parsed.Scheme = strings.SplitN(internalBase, "://", 2)[0]
	return parsed.String(), nil
}

func internalLoopbackBaseURL(r *http.Request) string {
	// Always use plain HTTP for loopback — the backend never terminates TLS itself.
	// Behind a reverse proxy, r.TLS / X-Forwarded-Proto reflect the external scheme,
	// not the local listener, so using them would produce https://127.0.0.1:443 which fails.

	// Try to get the actual listen port from the request's local address (Go 1.20+).
	if localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if _, port, err := net.SplitHostPort(localAddr.String()); err == nil && port != "" {
			return "http://127.0.0.1:" + port
		}
	}

	// Fallback: extract port from Host header (works for direct access like host:7777).
	host := strings.TrimSpace(r.Host)
	if host != "" {
		if _, port, err := net.SplitHostPort(host); err == nil && port != "" {
			return "http://127.0.0.1:" + port
		}
	}

	// Last resort: default HTTP port.
	return "http://127.0.0.1:80"
}

// Options handles OPTIONS requests for CORS preflight
func (h *SubtitlesHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}
