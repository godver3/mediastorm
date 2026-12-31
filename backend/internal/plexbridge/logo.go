package plexbridge

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
)

// Channel logos. Plex Web shows a guide's logos as plain <img> elements of the
// thumb a channel names, without a token and as it is: with Plex they are the
// guide provider's public pictures. Ours are the core's, so a channel's thumb
// is an address on the bridge that needs no token but carries a signature,
// which only the bridge can make: item numbers count up and would otherwise
// open every picture.

// logoKey reads the key that signs logo paths, or makes and keeps one. Without
// a place to keep it, logo paths last until the bridge restarts.
func logoKey(dir string) []byte {
	file := ""
	if dir != "" {
		file = filepath.Join(dir, "logo.key")
		if key, err := os.ReadFile(file); err == nil && len(key) == 32 {
			return key
		}
	}
	key := make([]byte, 32)
	rand.Read(key)
	if file != "" && os.MkdirAll(dir, 0o700) == nil {
		_ = os.WriteFile(file, key, 0o600)
	}
	return key
}

func (s *Server) logoSignature(num, version string) string {
	m := hmac.New(sha256.New, s.logoKey)
	m.Write([]byte(num + "/" + version))
	return hex.EncodeToString(m.Sum(nil)[:12])
}

// channelThumb is the address of a channel's logo. Plex Web loads it as it
// is, from app.plex.tv, so it names the server the way the client reached
// it; a path alone would go to app.plex.tv. Without r it is the path, for
// thumbs that go through the photo transcoder.
func (s *Server) channelThumb(r *http.Request, guid, tag string) string {
	if guid == "" || tag == "" {
		return ""
	}
	num, v := text(s.ids.num(guid)), version(tag)
	path := "/livetv/logos/" + num + "/" + v + "/" + s.logoSignature(num, v)
	if r == nil || r.Host == "" {
		return path
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return (&url.URL{Scheme: scheme, Host: r.Host, Path: path}).String()
}

// logoPath is the picture a logo path names, if its signature is right.
func (s *Server) logoPath(num, version, signature string) (string, bool) {
	if !hmac.Equal([]byte(signature), []byte(s.logoSignature(num, version))) {
		return "", false
	}
	return "/library/metadata/" + num + "/thumb/" + version, true
}

// handleLogo serves a channel's logo to anyone who has its path.
func (s *Server) handleLogo(w http.ResponseWriter, r *http.Request) {
	path, ok := s.logoPath(pathVar(r, "id"), pathVar(r, "version"), pathVar(r, "signature"))
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	rec, ok := s.fetchImage(r, path, 0)
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	sendImage(w, r, rec)
}
