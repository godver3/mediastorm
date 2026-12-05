package handlers

import (
	"encoding/json"
	"net/http"
	"novastream/config"
	"strings"
)

// AdminManifest serves the web app manifest that makes /admin installable as a
// home-screen app (PWA) on phones and desktops. It is public because browsers
// fetch manifests without credentials. An uploaded web-icon branding image
// replaces the bundled icons; it is resolved on each request so a change needs
// no restart.
func (h *AdminUIHandler) AdminManifest(w http.ResponseWriter, r *http.Request) {
	base := ""
	icons := []map[string]string{
		{"src": "", "sizes": "192x192", "type": "image/png", "purpose": "any"},
		{"src": "", "sizes": "512x512", "type": "image/png", "purpose": "any"},
	}
	if h.configManager != nil {
		if settings, err := h.configManager.Load(); err == nil {
			base = "/" + strings.Trim(settings.Server.BasePath, "/")
			if base == "/" {
				base = ""
			}
			if slot, ok := brandingSlots["web-icon"]; ok {
				if _, err := brandingImagePath(settings, slot); err == nil {
					icons = []map[string]string{{
						"src":     webUIBrandingURL(settings, base, "web-icon", "icon-512.png"),
						"sizes":   "any",
						"purpose": "any",
					}}
				}
			}
		}
	}
	if icons[0]["src"] == "" {
		icons[0]["src"] = staticBrandingURL(base, "icon-192.png")
		icons[1]["src"] = staticBrandingURL(base, "icon-512.png")
	}

	manifest := map[string]interface{}{
		"id":               base + "/admin",
		"name":             "mediastorm Admin",
		"short_name":       "mediastorm",
		"description":      "Manage your mediastorm server",
		"start_url":        base + "/admin",
		"scope":            base + "/",
		"display":          "standalone",
		"background_color": "#0d0d12",
		"theme_color":      "#0d0d12",
		"icons":            icons,
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "application/manifest+json")
	_ = json.NewEncoder(w).Encode(manifest)
}

// adminManifestURLFor is the manifest link for the admin and account pages.
func adminManifestURLFor(configManager *config.Manager) string {
	base := ""
	if configManager != nil {
		if settings, err := configManager.Load(); err == nil {
			base = "/" + strings.Trim(settings.Server.BasePath, "/")
			if base == "/" {
				base = ""
			}
		}
	}
	return base + "/admin/manifest.webmanifest"
}
