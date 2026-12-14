package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"novastream/internal/datastore"
	"novastream/models"
)

var (
	ErrStorageDirRequired   = errors.New("storage directory not provided")
	ErrUsernameRequired     = errors.New("username is required")
	ErrPasswordRequired     = errors.New("password is required")
	ErrDefaultPasswordOnly  = errors.New("master account no longer uses the default password")
	ErrAccountNotFound      = errors.New("account not found")
	ErrUsernameExists       = errors.New("username already exists")
	ErrInvalidCredentials   = errors.New("invalid username or password")
	ErrCannotDeleteMaster   = errors.New("cannot delete the master account")
	ErrCannotDeleteLastAcct = errors.New("cannot delete the last account")
	ErrMasterChanged        = errors.New("admin status has already changed")
	ErrAlreadyMaster        = errors.New("account is already the admin")
	ErrAccountExpired       = errors.New("account has expired")
)

const (
	// DefaultMasterPassword is the initial password for the master account.
	// Users should be warned to change this immediately.
	DefaultMasterPassword    = "admin"
	initialMasterPasswordEnv = "STRMR_INITIAL_ADMIN_PASSWORD"
)

// Service manages persistence of user accounts.
type Service struct {
	mu                      sync.RWMutex
	path                    string
	store                   *datastore.DataStore
	accountReader           accountReader
	accounts                map[string]models.Account
	initialMasterPassword   string
	bootstrapCredentialPath string
}

type accountReader interface {
	GetByUsername(context.Context, string) (*models.Account, error)
}

// InitialMasterPassword returns the bootstrap password only for the process
// that created the first master account. Existing installations return an
// empty string.
func (s *Service) InitialMasterPassword() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.initialMasterPassword
}

// SetBootstrapCredentialPath records the protected bootstrap file so it can be
// removed as soon as the master password is changed.
func (s *Service) SetBootstrapCredentialPath(path string) {
	s.mu.Lock()
	s.bootstrapCredentialPath = strings.TrimSpace(path)
	s.mu.Unlock()
}

// useDB returns true when the service is backed by PostgreSQL.
func (s *Service) useDB() bool { return s.store != nil }

// NewServiceWithStore creates an accounts service backed by PostgreSQL.
func NewServiceWithStore(store *datastore.DataStore) (*Service, error) {
	svc := &Service{
		store:         store,
		accountReader: store.Accounts(),
		accounts:      make(map[string]models.Account),
	}
	if err := svc.load(); err != nil {
		return nil, err
	}
	if err := svc.ensureMasterAccount(); err != nil {
		return nil, err
	}
	return svc, nil
}

// NewService creates an accounts service storing data inside the provided directory.
func NewService(storageDir string) (*Service, error) {
	if strings.TrimSpace(storageDir) == "" {
		return nil, ErrStorageDirRequired
	}

	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create accounts dir: %w", err)
	}

	svc := &Service{
		path:     filepath.Join(storageDir, "accounts.json"),
		accounts: make(map[string]models.Account),
	}

	if err := svc.load(); err != nil {
		return nil, err
	}

	if err := svc.ensureMasterAccount(); err != nil {
		return nil, err
	}

	return svc, nil
}

// List returns all accounts sorted by creation time.
func (s *Service) List() []models.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()

	accounts := make([]models.Account, 0, len(s.accounts))
	for _, a := range s.accounts {
		accounts = append(accounts, a)
	}

	sort.Slice(accounts, func(i, j int) bool {
		// Master account first, then by creation time
		if accounts[i].IsMaster != accounts[j].IsMaster {
			return accounts[i].IsMaster
		}
		return accounts[i].CreatedAt.Before(accounts[j].CreatedAt)
	})

	return accounts
}

// Get returns the account with the given ID if present.
func (s *Service) Get(id string) (models.Account, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return models.Account{}, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	account, ok := s.accounts[id]
	return account, ok
}

// GetByUsername returns the account with the given username if present.
func (s *Service) GetByUsername(username string) (models.Account, bool) {
	username = strings.TrimSpace(strings.ToLower(username))
	if username == "" {
		return models.Account{}, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, a := range s.accounts {
		if strings.ToLower(a.Username) == username {
			return a, true
		}
	}
	return models.Account{}, false
}

// Exists reports whether an account with the provided ID is registered.
func (s *Service) Exists(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	_, ok := s.accounts[id]
	return ok
}

// Create registers a new permanent account with the provided username and password.
func (s *Service) Create(username, password string) (models.Account, error) {
	return s.CreateWithExpiry(username, password, nil)
}

// CreateWithExpiry registers a new account with an optional expiration time.
// Pass nil for expiresAt to create a permanent account.
func (s *Service) CreateWithExpiry(username, password string, expiresAt *time.Time) (models.Account, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return models.Account{}, ErrUsernameRequired
	}

	password = strings.TrimSpace(password)
	if password == "" {
		return models.Account{}, ErrPasswordRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if username already exists (case-insensitive)
	lowerUsername := strings.ToLower(username)
	for _, a := range s.accounts {
		if strings.ToLower(a.Username) == lowerUsername {
			return models.Account{}, ErrUsernameExists
		}
	}

	// Hash the password
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return models.Account{}, fmt.Errorf("hash password: %w", err)
	}

	id := uuid.NewString()
	now := time.Now().UTC()
	account := models.Account{
		ID:           id,
		Username:     username,
		PasswordHash: string(hash),
		IsMaster:     false,
		ExpiresAt:    expiresAt,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	s.accounts[id] = account

	if err := s.saveLocked(); err != nil {
		delete(s.accounts, id)
		return models.Account{}, err
	}

	return account, nil
}

// IsExpired reports whether an account exists and has expired.
func (s *Service) IsExpired(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	account, ok := s.accounts[id]
	if !ok {
		return false
	}
	return account.IsExpired()
}

// ListExpired returns all accounts that have passed their expiry time.
func (s *Service) ListExpired() []models.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var expired []models.Account
	for _, a := range s.accounts {
		if a.IsExpired() {
			expired = append(expired, a)
		}
	}
	return expired
}

// Authenticate verifies the username and password, returning the account if valid.
func (s *Service) Authenticate(username, password string) (models.Account, error) {
	username = strings.TrimSpace(username)
	password = strings.TrimSpace(password)

	if username == "" || password == "" {
		return models.Account{}, ErrInvalidCredentials
	}

	account, found, err := s.accountForAuthentication(username)
	if err != nil {
		return models.Account{}, fmt.Errorf("load account for authentication: %w", err)
	}

	if !found {
		// Use bcrypt comparison anyway to prevent timing attacks
		_ = bcrypt.CompareHashAndPassword([]byte("$2a$10$dummy"), []byte(password))
		return models.Account{}, ErrInvalidCredentials
	}

	// Verify password
	if err := bcrypt.CompareHashAndPassword([]byte(account.PasswordHash), []byte(password)); err != nil {
		return models.Account{}, ErrInvalidCredentials
	}

	// Check if account has expired
	if account.IsExpired() {
		return models.Account{}, ErrAccountExpired
	}

	return account, nil
}

// accountForAuthentication treats PostgreSQL as authoritative when configured.
// Account recovery runs in a separate process, so the long-running server's
// startup cache may otherwise retain the previous password hash indefinitely.
func (s *Service) accountForAuthentication(username string) (models.Account, bool, error) {
	if s.accountReader != nil {
		account, err := s.accountReader.GetByUsername(context.Background(), username)
		if err != nil {
			return models.Account{}, false, err
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		if account == nil {
			// Remove a stale cached account if it was renamed or deleted externally.
			for id, cached := range s.accounts {
				if strings.EqualFold(cached.Username, username) {
					delete(s.accounts, id)
				}
			}
			return models.Account{}, false, nil
		}
		s.accounts[account.ID] = *account
		return *account, true, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, account := range s.accounts {
		if strings.EqualFold(account.Username, username) {
			return account, true, nil
		}
	}
	return models.Account{}, false, nil
}

// Rename changes the username for an account.
func (s *Service) Rename(id, newUsername string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrAccountNotFound
	}

	newUsername = strings.TrimSpace(newUsername)
	if newUsername == "" {
		return ErrUsernameRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	account, ok := s.accounts[id]
	if !ok {
		return ErrAccountNotFound
	}

	// Check if new username already exists (case-insensitive), excluding current account
	lowerUsername := strings.ToLower(newUsername)
	for _, a := range s.accounts {
		if a.ID != id && strings.ToLower(a.Username) == lowerUsername {
			return ErrUsernameExists
		}
	}

	account.Username = newUsername
	account.UpdatedAt = time.Now().UTC()
	s.accounts[id] = account

	return s.saveLocked()
}

// UpdatePassword changes the password for an account.
func (s *Service) UpdatePassword(id, newPassword string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrAccountNotFound
	}

	newPassword = strings.TrimSpace(newPassword)
	if newPassword == "" {
		return ErrPasswordRequired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	account, ok := s.accounts[id]
	if !ok {
		return ErrAccountNotFound
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	account.PasswordHash = string(hash)
	account.UpdatedAt = time.Now().UTC()
	s.accounts[id] = account

	if err := s.saveLocked(); err != nil {
		return err
	}
	if account.IsMaster && s.bootstrapCredentialPath != "" {
		_ = os.Remove(s.bootstrapCredentialPath)
		s.bootstrapCredentialPath = ""
		s.initialMasterPassword = ""
	}
	return nil
}

// ReplaceDefaultMasterPassword atomically replaces the legacy shared master
// password during first-login setup. It deliberately succeeds only while the
// master account still uses DefaultMasterPassword, preventing a stale setup
// request from overwriting a password that another request already changed.
func (s *Service) ReplaceDefaultMasterPassword(newPassword string) error {
	newPassword = strings.TrimSpace(newPassword)
	if newPassword == "" {
		return ErrPasswordRequired
	}
	if newPassword == DefaultMasterPassword {
		return ErrDefaultPasswordOnly
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var master models.Account
	found := false
	for _, account := range s.accounts {
		if account.IsMaster {
			master = account
			found = true
			break
		}
	}
	if !found {
		return ErrAccountNotFound
	}
	if err := bcrypt.CompareHashAndPassword([]byte(master.PasswordHash), []byte(DefaultMasterPassword)); err != nil {
		return ErrDefaultPasswordOnly
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	master.PasswordHash = string(hash)
	master.UpdatedAt = time.Now().UTC()
	previousMaster := s.accounts[master.ID]
	s.accounts[master.ID] = master
	if err := s.saveLocked(); err != nil {
		s.accounts[master.ID] = previousMaster
		return err
	}
	if s.bootstrapCredentialPath != "" {
		_ = os.Remove(s.bootstrapCredentialPath)
		s.bootstrapCredentialPath = ""
		s.initialMasterPassword = ""
	}
	return nil
}
