package jellyfinbridge

import (
	"bufio"
	"net"
	"net/http"
	"strings"

	"novastream/config"
)

// basePath is the configured Jellyfin "BaseUrl" ("" or e.g. "/jellyfin").
func (s *Server) basePath() string {
	base, ok := config.NormalizeJellyfinBaseURL(s.settings().BaseURL)
	if !ok {
		return ""
	}
	return base
}

// withBasePath serves the bridge under the configured base path, for a
// reverse proxy that maps https://host/jellyfin/ to the bridge without
// removing the prefix (Jellyfin's BaseUrl). Requests without the prefix are
// served as before, so clients added with the plain address and proxies
// that strip the prefix keep working. Redirects of prefixed requests keep
// the prefix.
func (s *Server) withBasePath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := s.basePath()
		// Duplicate slashes ("//jellyfin/...") are collapsed first, as the
		// router does for the rest of the path.
		rest, ok := cutBasePath(collapseSlashes(r.URL.Path), base)
		if base == "" || !ok {
			next.ServeHTTP(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = rest
		r2.URL.RawPath = ""
		if raw, ok := cutBasePath(collapseSlashes(r.URL.RawPath), base); ok {
			r2.URL.RawPath = raw
		}
		next.ServeHTTP(&basePathWriter{ResponseWriter: w, base: base}, r2)
	})
}

// collapseSlashes replaces runs of slashes with one.
func collapseSlashes(path string) string {
	for strings.Contains(path, "//") {
		path = strings.ReplaceAll(path, "//", "/")
	}
	return path
}

// cutBasePath removes base from the start of path (case-insensitively,
// like Jellyfin), at a segment boundary.
func cutBasePath(path, base string) (string, bool) {
	if base == "" || len(path) < len(base) || !strings.EqualFold(path[:len(base)], base) {
		return "", false
	}
	rest := path[len(base):]
	if rest == "" {
		return "/", true
	}
	if rest[0] != '/' {
		return "", false
	}
	return rest, true
}

// basePathWriter puts the base path in front of the server-relative
// redirects of a prefixed request (the bridge's handlers redirect to paths
// from the root). It keeps Hijack (the WebSocket) and Flush (streams)
// working.
type basePathWriter struct {
	http.ResponseWriter
	base string
}

func (w *basePathWriter) WriteHeader(code int) {
	h := w.ResponseWriter.Header()
	if loc := h.Get("Location"); strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") {
		h.Set("Location", w.base+loc)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *basePathWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *basePathWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return h.Hijack()
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *basePathWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// fromTrustedProxy reports whether the request came from loopback or a
// configured trusted proxy, the only senders whose X-Forwarded-* headers
// are believed (as for clientIP).
func (s *Server) fromTrustedProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || s.trustedProxy(ip))
}
