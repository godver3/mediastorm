package handlers

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"

	"novastream/models"
)

//go:embed admin_templates/*
var adminTemplates embed.FS

//go:embed testdata/big-buck-bunny.nzb
var bigBuckBunnyTestNZB []byte

const (
	adminSessionCookieName         = "strmr_admin_session"
	adminSessionDuration           = 24 * time.Hour
	adminSessionDurationRememberMe = 30 * 24 * time.Hour // 30 days
	adminSessionsDir               = "cache/sessions"
	adminSessionsFile              = "cache/sessions/admin.json"
)

// sessionContextKey is used to store session in request context
type adminSessionContextKey struct{}

// adminSessionFromContext retrieves the session from request context
func adminSessionFromContext(ctx context.Context) *models.Session {
	if session, ok := ctx.Value(adminSessionContextKey{}).(*models.Session); ok {
		return session
	}
	return nil
}

// adminSessionStore manages admin session tokens with file persistence
type adminSessionStore struct {
	mu       sync.RWMutex
	sessions map[string]time.Time // token -> expiry
}

var adminSessions = &adminSessionStore{
	sessions: make(map[string]time.Time),
}

func init() {
	adminSessions.load()
}

// sessionData is the JSON structure for persisted sessions
type sessionData struct {
	Token  string    `json:"token"`
	Expiry time.Time `json:"expiry"`
}

func (s *adminSessionStore) load() {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(adminSessionsFile)
	if err != nil {
		// File doesn't exist yet, that's fine
		return
	}

	var sessions []sessionData
	if err := json.Unmarshal(data, &sessions); err != nil {
		log.Printf("[admin-session] failed to parse sessions file: %v", err)
		return
	}

	now := time.Now()
	loaded := 0
	for _, sess := range sessions {
		if sess.Expiry.After(now) {
			s.sessions[sess.Token] = sess.Expiry
			loaded++
		}
	}
	if loaded > 0 {
		log.Printf("[admin-session] loaded %d valid sessions from disk", loaded)
	}
}

func (s *adminSessionStore) save() {
	// Ensure directory exists
	if err := os.MkdirAll(adminSessionsDir, 0700); err != nil {
		log.Printf("[admin-session] failed to create sessions directory: %v", err)
		return
	}

	s.mu.RLock()
	var sessions []sessionData
	now := time.Now()
	for token, expiry := range s.sessions {
		if expiry.After(now) {
			sessions = append(sessions, sessionData{Token: token, Expiry: expiry})
		}
	}
	s.mu.RUnlock()

	data, err := json.Marshal(sessions)
	if err != nil {
		log.Printf("[admin-session] failed to marshal sessions: %v", err)
		return
	}

	if err := os.WriteFile(adminSessionsFile, data, 0600); err != nil {
		log.Printf("[admin-session] failed to write sessions file: %v", err)
	}
}

func (s *adminSessionStore) create(duration time.Duration) string {
	s.mu.Lock()

	// Generate random token
	b := make([]byte, 32)
	rand.Read(b)
	token := hex.EncodeToString(b)

	s.sessions[token] = time.Now().Add(duration)

	// Cleanup expired sessions
	now := time.Now()
	for t, exp := range s.sessions {
		if exp.Before(now) {
			delete(s.sessions, t)
		}
	}

	s.mu.Unlock()
	s.save()

	return token
}

func (s *adminSessionStore) validate(token string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	exp, ok := s.sessions[token]
	if !ok {
		return false
	}
	return exp.After(time.Now())
}

func (s *adminSessionStore) revoke(token string) {
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
	s.save()
}

// SettingsGroups defines the order and labels for settings groups
var SettingsGroups = []map[string]string{
	{"id": "providers", "label": "Streaming Setup"},
	{"id": "searchFiltering", "label": "Playback & Results"},
	{"id": "experience", "label": "Home & Appearance"},
	{"id": "services", "label": "Content & Integrations"},
	{"id": "server", "label": "Server & Network"},
}

// --- Performance monitoring ---

var processStartTime = time.Now()
