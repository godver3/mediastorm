package sessions

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"novastream/internal/datastore"
	"novastream/models"
)

// GetSessionsForAccount returns all active sessions for an account.
func (s *Service) GetSessionsForAccount(accountID string) []models.Session {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var sessions []models.Session
	for _, session := range s.sessions {
		if session.AccountID == accountID && !session.IsExpired() {
			sessions = append(sessions, session)
		}
	}
	return sessions
}

// Refresh rotates the token and extends a normal account session. Scoped share
// sessions have an absolute expiry and cannot be refreshed.
func (s *Service) Refresh(token string) (models.Session, error) {
	return s.RefreshForClient(token, "")
}

// RefreshForClient rotates a session while binding it to the requesting device.
func (s *Service) RefreshForClient(token, clientID string) (models.Session, error) {
	newToken, err := generateToken()
	if err != nil {
		return models.Session{}, err
	}
	if _, err := s.Validate(token); err != nil {
		return models.Session{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[token]
	if !ok {
		return models.Session{}, ErrSessionNotFound
	}

	if session.IsExpired() {
		delete(s.sessions, token)
		if s.useDB() {
			_ = s.store.Sessions().Delete(context.Background(), token)
		} else {
			_ = s.saveLocked()
		}
		return models.Session{}, ErrSessionExpired
	}
	if session.Scope != "" {
		return models.Session{}, ErrRefreshNotAllowed
	}

	originalSession := session
	oldToken := session.Token
	session.Token = newToken
	session.ExpiresAt = time.Now().UTC().Add(s.sessionDuration)
	if clientID = strings.TrimSpace(clientID); clientID != "" && session.ClientID == "" {
		session.ClientID = clientID
	}
	if s.useDB() {
		if err := s.store.Sessions().Create(context.Background(), &session); err != nil {
			return models.Session{}, err
		}
		if err := s.store.Sessions().Delete(context.Background(), oldToken); err != nil {
			_ = s.store.Sessions().Delete(context.Background(), newToken)
			return models.Session{}, err
		}
	}
	delete(s.sessions, oldToken)
	s.sessions[newToken] = session
	if !s.useDB() {
		if err := s.saveLocked(); err != nil {
			delete(s.sessions, newToken)
			s.sessions[oldToken] = originalSession
			return models.Session{}, err
		}
	}

	return session, nil
}

// Cleanup removes all expired sessions.
func (s *Service) Cleanup() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := 0
	now := time.Now()
	for token, session := range s.sessions {
		if now.After(session.ExpiresAt) {
			delete(s.sessions, token)
			count++
		}
	}
	if count > 0 {
		if s.useDB() {
			_, _ = s.store.Sessions().DeleteExpired(context.Background())
		} else {
			_ = s.saveLocked()
		}
	}
	return count
}

// cleanupLoop periodically removes expired sessions.
func (s *Service) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for range ticker.C {
		s.Cleanup()
	}
}

// generateToken creates a cryptographically secure random token.
func generateToken() (string, error) {
	bytes := make([]byte, TokenLength)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(bytes), nil
}

// Count returns the total number of active sessions.
func (s *Service) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}

// load reads sessions from the JSON file on disk (or from the database).
func (s *Service) load() error {
	if s.useDB() {
		sessions, err := s.store.Sessions().List(context.Background())
		if err != nil {
			return fmt.Errorf("load sessions from db: %w", err)
		}
		s.sessions = make(map[string]models.Session, len(sessions))
		for _, sess := range sessions {
			s.sessions[sess.Token] = sess
		}
		return nil
	}

	if s.path == "" {
		return nil // No persistence configured
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // No sessions file yet, start fresh
	}
	if err != nil {
		return fmt.Errorf("open sessions file: %w", err)
	}
	defer file.Close()

	var stored []models.Session
	dec := json.NewDecoder(file)
	if err := dec.Decode(&stored); err != nil {
		return fmt.Errorf("decode sessions: %w", err)
	}

	// Load sessions, filtering out expired ones
	now := time.Now()
	s.sessions = make(map[string]models.Session, len(stored))
	for _, session := range stored {
		if strings.TrimSpace(session.Token) == "" {
			continue
		}
		if now.After(session.ExpiresAt) {
			continue // Skip expired sessions
		}
		s.sessions[session.Token] = session
	}

	return nil
}

// saveLocked writes sessions to the JSON file (or syncs to DB). Must be called with mu held.
func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	if s.path == "" {
		return nil // No persistence configured
	}

	// Convert map to slice for JSON encoding
	sessions := make([]models.Session, 0, len(s.sessions))
	for _, session := range s.sessions {
		sessions = append(sessions, session)
	}

	// Write to temp file first, then rename (atomic write)
	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create sessions temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(sessions); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode sessions: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync sessions: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close sessions temp file: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace sessions file: %w", err)
	}

	return nil
}

// syncToDB writes the full in-memory sessions state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		// Get existing DB state to detect deletes
		existing, err := tx.Sessions().List(ctx)
		if err != nil {
			return err
		}
		dbTokens := make(map[string]bool, len(existing))
		for _, sess := range existing {
			dbTokens[sess.Token] = true
		}
		// Upsert all in-memory sessions
		for _, sess := range s.sessions {
			s := sess
			if dbTokens[sess.Token] {
				// Session exists in DB — delete and re-create (sessions have no Update method)
				if err := tx.Sessions().Delete(ctx, s.Token); err != nil {
					return err
				}
			}
			if err := tx.Sessions().Create(ctx, &s); err != nil {
				return err
			}
			delete(dbTokens, sess.Token)
		}
		// Delete sessions removed from memory
		for token := range dbTokens {
			if err := tx.Sessions().Delete(ctx, token); err != nil {
				return err
			}
		}
		return nil
	})
}

// SessionLookupFunc loads a session by token; it returns (nil, nil) when the
// session does not exist.
type SessionLookupFunc func(ctx context.Context, token string) (*models.Session, error)

func (f SessionLookupFunc) Get(ctx context.Context, token string) (*models.Session, error) {
	return f(ctx, token)
}

// NewServiceWithLookup creates an in-memory service whose validation reads
// through lookup, as the PostgreSQL-backed service does. It lets callers test
// how they handle session store failures.
func NewServiceWithLookup(lookup SessionLookupFunc, sessionDuration time.Duration) *Service {
	if sessionDuration <= 0 {
		sessionDuration = DefaultSessionDuration
	}
	return &Service{
		sessionReader:   lookup,
		sessions:        make(map[string]models.Session),
		sessionDuration: sessionDuration,
	}
}
