package hlsrelay

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var uriAttribute = regexp.MustCompile(`\bURI="([^"]*)"`)
var methodAttribute = regexp.MustCompile(`(?:^|,)METHOD=([^,]+)`)

func (p *Relay) rewritePlaylist(body string, base *url.URL) (string, error) {
	return p.rewritePlaylistFor(body, base, tsOther)
}

// rewritePlaylistFor rewrites a playlist whose segments keep only `only` (layout mode).
func (p *Relay) rewritePlaylistFor(body string, base *url.URL, only tsKind) (string, error) {
	lines := strings.Split(body, "\n")
	if p.layout && layoutPlaylistEligible(lines) {
		return p.rewriteLayoutPlaylist(lines, base, only)
	}
	encrypted := false
	// Layout mode, master playlist: the kind each media playlist carries.
	variantOnly := tsOther
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#EXT-X-KEY:") {
			method := methodAttribute.FindStringSubmatch(strings.TrimPrefix(trimmed, "#EXT-X-KEY:"))
			encrypted = len(method) != 2 || method[1] != "NONE"
		}
		if trimmed == "" {
			continue
		}
		if p.layout && strings.HasPrefix(trimmed, "#EXT-X-STREAM-INF:") {
			variantOnly = tsOther
			if audioGroupAttribute.MatchString(trimmed) {
				variantOnly = tsVideo
			}
		}
		if !strings.HasPrefix(trimmed, "#") {
			local, err := p.resolveResourceOnly(base, trimmed, !encrypted, variantOnly)
			variantOnly = tsOther
			if err != nil {
				return "", err
			}
			lines[i] = local
			continue
		}
		var rewriteErr error
		// Keys and initialization sections are opaque. Only media parts may
		// contain the camouflage, and AES-encrypted media must stay byte-exact.
		normalize := strings.HasPrefix(trimmed, "#EXT-X-PART:") && !encrypted
		renditionOnly := tsOther
		if p.layout && strings.HasPrefix(trimmed, "#EXT-X-MEDIA:") && audioTypeAttribute.MatchString(trimmed) {
			renditionOnly = tsAudio
		}
		lines[i] = uriAttribute.ReplaceAllStringFunc(line, func(attribute string) string {
			uri := uriAttribute.FindStringSubmatch(attribute)[1]
			local, err := p.resolveResourceOnly(base, uri, normalize, renditionOnly)
			if err != nil {
				rewriteErr = err
				return attribute
			}
			return `URI="` + local + `"`
		})
		if rewriteErr != nil {
			return "", rewriteErr
		}
	}
	return strings.Join(lines, "\n"), nil
}

var (
	audioGroupAttribute = regexp.MustCompile(`(?:[:,])AUDIO="[^"]+"`)
	audioTypeAttribute  = regexp.MustCompile(`(?:[:,])TYPE=AUDIO(?:,|$)`)
)

func (p *Relay) resolveResourceOnly(base *url.URL, ref string, normalize bool, only tsKind) (string, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("invalid HLS resource URI")
	}
	u = base.ResolveReference(u)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported HLS resource scheme")
	}
	return p.register(resource{url: u.String(), normalize: normalize, only: only})
}

func (p *Relay) resolveResource(base *url.URL, ref string, normalize bool) (string, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("invalid HLS resource URI")
	}
	u = base.ResolveReference(u)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported HLS resource scheme")
	}
	return p.register(resource{url: u.String(), normalize: normalize})
}
