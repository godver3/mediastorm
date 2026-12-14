package handlers

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gorilla/mux"

	"novastream/config"
)

func (h *SettingsHandler) ServeWebIcon(w http.ResponseWriter, r *http.Request) {
	settings, err := h.Manager.Load()
	if err == nil {
		if localPath, pathErr := h.brandingImagePath(settings, brandingSlots["web-icon"]); pathErr == nil {
			w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
			http.ServeFile(w, r, localPath)
			return
		}
	}

	data, readErr := staticAssets.ReadFile("static/favicon-32.png")
	if readErr != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *SettingsHandler) ServeAppleTouchIcon(w http.ResponseWriter, r *http.Request) {
	settings, err := h.Manager.Load()
	if err == nil {
		if localPath, pathErr := h.brandingImagePath(settings, brandingSlots["web-icon"]); pathErr == nil {
			w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
			http.ServeFile(w, r, localPath)
			return
		}
	}

	data, readErr := staticAssets.ReadFile("static/icon-180.png")
	if readErr != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *SettingsHandler) brandingSlotFromRequest(r *http.Request) (brandingSlot, bool) {
	name := strings.TrimSpace(mux.Vars(r)["slot"])
	if name == "" {
		name = strings.TrimSpace(mux.Vars(r)["image"])
	}
	slot, ok := brandingSlots[name]
	return slot, ok
}

func (h *SettingsHandler) brandingImageDir(settings config.Settings) string {
	return brandingImageDir(settings)
}

func (h *SettingsHandler) brandingImagePath(settings config.Settings, slot brandingSlot) (string, error) {
	return brandingImagePath(settings, slot)
}

// brandingImageDir returns the on-disk directory where uploaded branding
// images are stored for the given settings.
func brandingImageDir(settings config.Settings) string {
	baseDir := strings.TrimSpace(settings.Cache.Directory)
	if baseDir == "" {
		baseDir = "cache"
	}
	return filepath.Join(baseDir, "branding")
}

// brandingImagePath returns the path to an uploaded branding image for the
// given slot, or os.ErrNotExist if none has been uploaded.
func brandingImagePath(settings config.Settings, slot brandingSlot) (string, error) {
	dir := brandingImageDir(settings)
	for _, ext := range []string{".png", ".jpg"} {
		localPath := filepath.Join(dir, slot.FileName+ext)
		if _, err := os.Stat(localPath); err == nil {
			return localPath, nil
		}
	}
	return "", os.ErrNotExist
}

// webUIBrandingURL returns the public URL for an admin webui branding surface,
// preferring a custom uploaded branding image (slotName) when present and
// falling back to the bundled static asset (defaultStatic). base is the server
// base-path prefix (may be empty). Cache-busting versions are appended so
// updates are picked up immediately.
func webUIBrandingURL(settings config.Settings, base, slotName, defaultStatic string) string {
	if slot, ok := brandingSlots[slotName]; ok {
		if localPath, err := brandingImagePath(settings, slot); err == nil {
			v := int64(0)
			if info, statErr := os.Stat(localPath); statErr == nil {
				v = info.ModTime().Unix()
			}
			return fmt.Sprintf("%s/api/branding/images/%s?v=%d", base, slot.FileName, v)
		}
	}
	return staticBrandingURL(base, defaultStatic)
}

func staticBrandingURL(base, defaultStatic string) string {
	url := base + "/api/static/" + defaultStatic
	if version := staticAssetVersion(defaultStatic); version != "" {
		url += "?v=" + version
	}
	return url
}

func staticAssetVersion(defaultStatic string) string {
	data, err := staticAssets.ReadFile("static/" + defaultStatic)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)[:12]
}

// redactSettings replaces sensitive credentials with a placeholder so
// non-master users cannot read API keys, passwords, or tokens.
func redactSettings(s *config.Settings) {
	const redacted = "••••••••"
	mask := func(v *string) {
		if *v != "" {
			*v = redacted
		}
	}

	// Server
	mask(&s.Server.HomepageAPIKey)

	// Usenet providers
	for i := range s.Usenet {
		mask(&s.Usenet[i].Password)
	}
	for i := range s.UsenetEngines {
		mask(&s.UsenetEngines[i].APIKey)
		mask(&s.UsenetEngines[i].Password)
		mask(&s.UsenetEngines[i].WebDAVPassword)
	}

	// Indexers (Newznab/Torznab)
	for i := range s.Indexers {
		mask(&s.Indexers[i].APIKey)
	}

	// Torrent scrapers (Prowlarr/Jackett)
	for i := range s.TorrentScrapers {
		mask(&s.TorrentScrapers[i].APIKey)
		if strings.EqualFold(strings.TrimSpace(s.TorrentScrapers[i].Type), "stremio-direct") {
			mask(&s.TorrentScrapers[i].URL)
		}
	}

	// Metadata API keys
	mask(&s.Metadata.TVDBAPIKey)
	mask(&s.Metadata.TMDBAPIKey)
	mask(&s.Metadata.AIAPIKey)
	mask(&s.Metadata.GeminiAPIKey)
	mask(&s.Playback.YouTubeProxyURL)
	mask(&s.Playback.Thumbnails.SeekrAPIKey)

	// WebDAV
	mask(&s.WebDAV.Password)

	// Debrid providers
	for i := range s.Streaming.DebridProviders {
		mask(&s.Streaming.DebridProviders[i].APIKey)
		mask(&s.Streaming.DebridProviders[i].ProxyURL)
	}

	// SABnzbd
	mask(&s.SABnzbd.FallbackAPIKey)

	// Subtitles
	mask(&s.Subtitles.OpenSubtitlesPassword)
	mask(&s.Subtitles.SubDLAPIKey)
	mask(&s.Subtitles.SubSourceAPIKey)

	// MDBList
	mask(&s.MDBList.APIKey)
	for i := range s.MDBList.Accounts {
		mask(&s.MDBList.Accounts[i].APIKey)
	}
	for i := range s.PublicMetaDB.Accounts {
		mask(&s.PublicMetaDB.Accounts[i].APIKey)
	}

	// Trakt (legacy fields + account-level tokens)
	mask(&s.Trakt.ClientSecret)
	mask(&s.Trakt.AccessToken)
	mask(&s.Trakt.RefreshToken)
	for i := range s.Trakt.Accounts {
		mask(&s.Trakt.Accounts[i].ClientSecret)
		mask(&s.Trakt.Accounts[i].AccessToken)
		mask(&s.Trakt.Accounts[i].RefreshToken)
	}

	// Simkl account credentials
	for i := range s.Simkl.Accounts {
		mask(&s.Simkl.Accounts[i].ClientSecret)
		mask(&s.Simkl.Accounts[i].AccessToken)
		mask(&s.Simkl.Accounts[i].RefreshToken)
	}

	// Self-hosted Scrob credentials
	for i := range s.Scrob.Accounts {
		mask(&s.Scrob.Accounts[i].APIKey)
		mask(&s.Scrob.Accounts[i].Password)
		mask(&s.Scrob.Accounts[i].TOTPSecret)
	}

	// Plex (legacy field + account-level tokens)
	mask(&s.Plex.AuthToken)
	for i := range s.Plex.Accounts {
		mask(&s.Plex.Accounts[i].AuthToken)
	}

	// Jellyfin account tokens
	for i := range s.Jellyfin.Accounts {
		mask(&s.Jellyfin.Accounts[i].Token)
	}

	// Live provider URLs and credentials. Playlist, manifest, proxy, and EPG
	// URLs can contain embedded credentials or signed query parameters.
	mask(&s.Live.PlaylistURL)
	mask(&s.Live.ManifestURL)
	mask(&s.Live.ProxyURL)
	mask(&s.Live.HDHomeRunGuideEmail)
	mask(&s.Live.HDHomeRunGuideDeviceIDs)
	mask(&s.Live.XtreamHost)
	mask(&s.Live.XtreamUsername)
	mask(&s.Live.XtreamPassword)
	mask(&s.Live.StalkerPortalURL)
	mask(&s.Live.StalkerMAC)
	mask(&s.Live.StalkerSerialNumber)
	mask(&s.Live.StalkerDeviceID)
	mask(&s.Live.StalkerDeviceID2)
	mask(&s.Live.StalkerSignature)
	mask(&s.Live.EPG.XmltvUrl)
	for i := range s.Live.EPG.Sources {
		mask(&s.Live.EPG.Sources[i].URL)
	}
	for i := range s.Live.Sources {
		mask(&s.Live.Sources[i].PlaylistURL)
		mask(&s.Live.Sources[i].ManifestURL)
		mask(&s.Live.Sources[i].ProxyURL)
		mask(&s.Live.Sources[i].HDHomeRunGuideEmail)
		mask(&s.Live.Sources[i].HDHomeRunGuideDeviceIDs)
		mask(&s.Live.Sources[i].XtreamHost)
		mask(&s.Live.Sources[i].XtreamUsername)
		mask(&s.Live.Sources[i].XtreamPassword)
		mask(&s.Live.Sources[i].StalkerPortalURL)
		mask(&s.Live.Sources[i].StalkerMAC)
		mask(&s.Live.Sources[i].StalkerSerialNumber)
		mask(&s.Live.Sources[i].StalkerDeviceID)
		mask(&s.Live.Sources[i].StalkerDeviceID2)
		mask(&s.Live.Sources[i].StalkerSignature)
		mask(&s.Live.Sources[i].EPG.XmltvUrl)
		for j := range s.Live.Sources[i].EPG.Sources {
			mask(&s.Live.Sources[i].EPG.Sources[j].URL)
		}
	}
	for i := range s.Live.PlaylistSources {
		mask(&s.Live.PlaylistSources[i].PlaylistURL)
		mask(&s.Live.PlaylistSources[i].ManifestURL)
		mask(&s.Live.PlaylistSources[i].ProxyURL)
		mask(&s.Live.PlaylistSources[i].HDHomeRunGuideEmail)
		mask(&s.Live.PlaylistSources[i].HDHomeRunGuideDeviceIDs)
		mask(&s.Live.PlaylistSources[i].XtreamHost)
		mask(&s.Live.PlaylistSources[i].XtreamUsername)
		mask(&s.Live.PlaylistSources[i].XtreamPassword)
		mask(&s.Live.PlaylistSources[i].StalkerPortalURL)
		mask(&s.Live.PlaylistSources[i].StalkerMAC)
		mask(&s.Live.PlaylistSources[i].StalkerSerialNumber)
		mask(&s.Live.PlaylistSources[i].StalkerDeviceID)
		mask(&s.Live.PlaylistSources[i].StalkerDeviceID2)
		mask(&s.Live.PlaylistSources[i].StalkerSignature)
		mask(&s.Live.PlaylistSources[i].EPG.XmltvUrl)
		for j := range s.Live.PlaylistSources[i].EPG.Sources {
			mask(&s.Live.PlaylistSources[i].EPG.Sources[j].URL)
		}
	}

	// Database URL (may contain credentials in the connection string)
	mask(&s.Database.URL)
}

const redactedPlaceholder = "••••••••"

// endpointKey normalises the identity fields of a settings list entry.
func endpointKey(parts ...string) string {
	for i, p := range parts {
		parts[i] = strings.ToLower(strings.TrimRight(strings.TrimSpace(p), "/"))
	}
	return strings.Join(parts, "\x00")
}

// restoreMatched pairs each incoming entry with a stored entry and lets apply
// restore its placeholders. keys go from strictest to loosest: every entry is
// first matched on keys[0] (so two same-provider entries swapped in the list
// keep their own secrets), and only still-unmatched entries fall back to the
// looser keys (so a renamed entry keeps its secret). Within a pass the same
// index is preferred. Entries with no match get a zero-valued "old", so any
// remaining placeholder is cleared rather than inheriting another secret.
func restoreMatched[T any](incoming, existing []T, apply func(in *T, old T), keys ...func(T) string) {
	used := make([]bool, len(existing))
	matched := make([]int, len(incoming))
	for i := range matched {
		matched[i] = -1
	}
	for _, key := range keys {
		for i := range incoming {
			if matched[i] >= 0 {
				continue
			}
			k := key(incoming[i])
			if i < len(existing) && !used[i] && key(existing[i]) == k {
				matched[i], used[i] = i, true
				continue
			}
			for j := range existing {
				if !used[j] && key(existing[j]) == k {
					matched[i], used[j] = j, true
					break
				}
			}
		}
	}
	for i := range incoming {
		var old T
		if matched[i] >= 0 {
			old = existing[matched[i]]
		}
		apply(&incoming[i], old)
	}
}
