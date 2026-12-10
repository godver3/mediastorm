package config

import "strings"

// jellyfinBridgeRouteRoots are the first path segments the Jellyfin bridge
// serves (lowercase; jellyfin-web lives under /web). A base URL starting
// with one of them would swallow the unprefixed requests to those routes.
// A test in the bridge package checks the list against its router.
var jellyfinBridgeRouteRoots = map[string]bool{
	"artists": true, "branding": true, "channels": true, "clientlog": true, "collections": true,
	"displaypreferences": true, "favoriteitems": true, "genres": true, "getutctime": true,
	"items": true, "library": true, "livestreams": true, "livetv": true, "localization": true,
	"mediasegments": true, "movies": true, "musicgenres": true, "persons": true, "playback": true,
	"playeditems": true, "playlists": true, "plugins": true, "quickconnect": true, "sessions": true,
	"shows": true, "socket": true, "studios": true, "syncplay": true, "system": true,
	"userfavoriteitems": true, "useritems": true, "userplayeditems": true, "users": true,
	"userviews": true, "videos": true, "web": true,
	// Jellyfin API roots the bridge may serve later (search, playing items,
	// years, ...): kept reserved so a base URL stays valid when it does.
	"albumartists": true, "albums": true, "audio": true, "auth": true, "devices": true,
	"environment": true, "packages": true, "playingitems": true, "repositories": true,
	"scheduledtasks": true, "search": true, "songs": true, "startup": true, "trailers": true,
	"years": true,
}

// NormalizeJellyfinBaseURL returns a Jellyfin bridge base URL (Jellyfin's
// "BaseUrl" network setting) in canonical form: "" for none, else
// "/segment[/segment...]" without a trailing slash. ok is false for values
// that are not a plain URL path, and for those whose first segment is one of
// the bridge's own routes (/web, /users, /items, ...), which requests
// without the prefix still need.
func NormalizeJellyfinBaseURL(raw string) (string, bool) {
	raw = strings.Trim(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", true
	}
	segments := strings.Split(raw, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
		for _, c := range seg {
			ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~'
			if !ok {
				return "", false
			}
		}
	}
	if jellyfinBridgeRouteRoots[strings.ToLower(segments[0])] {
		return "", false
	}
	return "/" + raw, true
}
