package livelineup

import (
	"context"
	"fmt"
	"sync"
)

// Store persists one document per scope.
type Store interface {
	ListLineups(ctx context.Context) (map[Scope]*Document, error)
	PutLineup(ctx context.Context, scope Scope, doc *Document, updatedBy string) error
	DeleteLineup(ctx context.Context, scope Scope) error
}

// Service keeps every lineup document in memory (there is one per household
// and per customised profile, each small) and hands out compiled views for
// the channel pipeline, which runs on every channel page request.
type Service struct {
	store Store

	mu        sync.RWMutex
	loaded    bool
	docs      map[Scope]*Document
	views     map[viewKey]*View
	hasAccess bool
}

type viewKey struct {
	accountID string
	profileID string
	mode      Mode
}

// NewService returns a lineup service. With a nil store the lineups live in
// memory only (tests, or a server started without a database).
func NewService(store Store) *Service {
	if store == nil {
		store = &memoryStore{docs: make(map[Scope]*Document)}
	}
	return &Service{store: store}
}

// ensureLoaded reads all documents once. A failed read is not cached, so the
// next call tries again instead of serving an unrestricted lineup.
func (s *Service) ensureLoaded(ctx context.Context) error {
	s.mu.RLock()
	loaded := s.loaded
	s.mu.RUnlock()
	if loaded {
		return nil
	}
	docs, err := s.store.ListLineups(ctx)
	if err != nil {
		return fmt.Errorf("load live lineups: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		if docs == nil {
			docs = make(map[Scope]*Document)
		}
		s.docs = docs
		s.loaded = true
		s.refreshLocked()
	}
	return nil
}

// refreshLocked drops compiled views after any change.
func (s *Service) refreshLocked() {
	s.views = make(map[viewKey]*View)
	s.hasAccess = false
	for _, doc := range s.docs {
		if doc.HasAccessRules() {
			s.hasAccess = true
			break
		}
	}
}

// Get returns a copy of the document stored for scope (empty when none is).
func (s *Service) Get(ctx context.Context, scope Scope) (*Document, error) {
	if err := s.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.docs[scope].Clone(), nil
}

// Inherited returns what the levels above scope say together: nothing for
// the server, the server document for a household, and server plus household
// for a profile (accountID is the profile's household).
func (s *Service) Inherited(ctx context.Context, scope Scope, accountID string) (*Document, error) {
	if err := s.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch scope.Type {
	case ScopeAccount:
		return MergeChain(s.docs[Scope{Type: ScopeServer}]), nil
	case ScopeProfile:
		return MergeChain(s.docs[Scope{Type: ScopeServer}], s.accountDocLocked(accountID)), nil
	}
	return &Document{}, nil
}

// AccessRules returns the merged server and household documents: the levels
// that decide what a household may use.
func (s *Service) AccessRules(ctx context.Context, accountID string) (*Document, error) {
	if err := s.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return MergeChain(s.docs[Scope{Type: ScopeServer}], s.accountDocLocked(accountID)), nil
}

func (s *Service) accountDocLocked(accountID string) *Document {
	if accountID == "" {
		return nil
	}
	return s.docs[Scope{Type: ScopeAccount, ID: accountID}]
}

// Save validates and stores doc for scope. An empty document removes the
// scope's row, so the level follows its parent again.
func (s *Service) Save(ctx context.Context, scope Scope, doc *Document, updatedBy string) error {
	if !scope.Valid() {
		return invalid("unknown scope")
	}
	if err := s.ensureLoaded(ctx); err != nil {
		return err
	}
	doc = doc.Clone()
	if err := doc.Normalize(scope.Type == ScopeProfile); err != nil {
		return err
	}
	if doc.IsEmpty() {
		return s.Reset(ctx, scope)
	}
	if err := s.store.PutLineup(ctx, scope, doc, updatedBy); err != nil {
		return fmt.Errorf("save live lineup: %w", err)
	}
	s.mu.Lock()
	s.docs[scope] = doc
	s.refreshLocked()
	s.mu.Unlock()
	return nil
}

// Reset removes everything scope changes.
func (s *Service) Reset(ctx context.Context, scope Scope) error {
	if !scope.Valid() {
		return invalid("unknown scope")
	}
	if err := s.ensureLoaded(ctx); err != nil {
		return err
	}
	if err := s.store.DeleteLineup(ctx, scope); err != nil {
		return fmt.Errorf("reset live lineup: %w", err)
	}
	s.mu.Lock()
	delete(s.docs, scope)
	s.refreshLocked()
	s.mu.Unlock()
	return nil
}

// View returns the compiled lineup for a profile of a household, or nil when
// nothing changes what the providers list. Either ID may be empty.
func (s *Service) View(ctx context.Context, accountID, profileID string, mode Mode) (*View, error) {
	if s == nil {
		return nil, nil
	}
	if err := s.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	key := viewKey{accountID: accountID, profileID: profileID, mode: mode}
	s.mu.RLock()
	view, cached := s.views[key]
	s.mu.RUnlock()
	if cached {
		return view, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if view, cached = s.views[key]; cached {
		return view, nil
	}
	var profileDoc *Document
	if profileID != "" && mode == ModeFull {
		profileDoc = s.docs[Scope{Type: ScopeProfile, ID: profileID}]
	}
	view = Compile(MergeChain(s.docs[Scope{Type: ScopeServer}], s.accountDocLocked(accountID), profileDoc), mode)
	s.views[key] = view
	return view, nil
}

// HasAccessRules reports whether any level allows or blocks anything, which
// is when channel permission checks have to consult the lineup.
func (s *Service) HasAccessRules(ctx context.Context) (bool, error) {
	if s == nil {
		return false, nil
	}
	if err := s.ensureLoaded(ctx); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hasAccess, nil
}

// Customised lists the scopes of one type that have a stored document.
func (s *Service) Customised(ctx context.Context, scopeType string) (map[string]bool, error) {
	if err := s.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]bool)
	for scope := range s.docs {
		if scope.Type == scopeType {
			out[scope.ID] = true
		}
	}
	return out, nil
}

type memoryStore struct {
	mu   sync.Mutex
	docs map[Scope]*Document
}

func (m *memoryStore) ListLineups(context.Context) (map[Scope]*Document, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[Scope]*Document, len(m.docs))
	for scope, doc := range m.docs {
		out[scope] = doc.Clone()
	}
	return out, nil
}

func (m *memoryStore) PutLineup(_ context.Context, scope Scope, doc *Document, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.docs[scope] = doc.Clone()
	return nil
}

func (m *memoryStore) DeleteLineup(_ context.Context, scope Scope) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.docs, scope)
	return nil
}
