package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"novastream/internal/datastore"
	"novastream/models"
)

// SetMaxStreams updates the concurrent VOD stream limit for an account.
func (s *Service) SetMaxStreams(id string, maxStreams int) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrAccountNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	account, ok := s.accounts[id]
	if !ok {
		return ErrAccountNotFound
	}

	account.MaxStreams = maxStreams
	account.UpdatedAt = time.Now().UTC()
	s.accounts[id] = account

	return s.saveLocked()
}

// TransferMaster atomically moves administrator status from the current master
// account to another account. The source ID prevents an already-demoted session
// from transferring the role again after a concurrent handoff.
func (s *Service) TransferMaster(sourceID, targetID string) error {
	sourceID = strings.TrimSpace(sourceID)
	targetID = strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return ErrAccountNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	source, sourceOK := s.accounts[sourceID]
	target, targetOK := s.accounts[targetID]
	if !sourceOK || !targetOK {
		return ErrAccountNotFound
	}
	if !source.IsMaster {
		return ErrMasterChanged
	}
	if sourceID == targetID || target.IsMaster {
		return ErrAlreadyMaster
	}
	if target.IsExpired() {
		return ErrAccountExpired
	}

	now := time.Now().UTC()
	previousSource := source
	previousTarget := target
	source.IsMaster = false
	source.UpdatedAt = now
	target.IsMaster = true
	target.UpdatedAt = now
	s.accounts[sourceID] = source
	s.accounts[targetID] = target

	if err := s.saveLocked(); err != nil {
		s.accounts[sourceID] = previousSource
		s.accounts[targetID] = previousTarget
		return err
	}

	return nil
}

// Delete removes an account by ID. The master account cannot be deleted.
func (s *Service) Delete(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrAccountNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	account, ok := s.accounts[id]
	if !ok {
		return ErrAccountNotFound
	}

	if account.IsMaster {
		return ErrCannotDeleteMaster
	}

	if len(s.accounts) <= 1 {
		return ErrCannotDeleteLastAcct
	}

	delete(s.accounts, id)

	return s.saveLocked()
}

// GetMasterAccount returns the master account.
func (s *Service) GetMasterAccount() (models.Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, a := range s.accounts {
		if a.IsMaster {
			return a, true
		}
	}
	return models.Account{}, false
}

// HasDefaultPassword checks if the master account still has the default password.
func (s *Service) HasDefaultPassword() bool {
	master, ok := s.GetMasterAccount()
	if !ok {
		return false
	}

	err := bcrypt.CompareHashAndPassword([]byte(master.PasswordHash), []byte(DefaultMasterPassword))
	return err == nil
}

// ensureMasterAccount creates the master account if it doesn't exist.
func (s *Service) ensureMasterAccount() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if master account exists
	for _, a := range s.accounts {
		if a.IsMaster {
			return nil
		}
	}

	initialPassword := strings.TrimSpace(os.Getenv(initialMasterPasswordEnv))
	if initialPassword == "" {
		initialPassword = DefaultMasterPassword
	}

	// Create the first master account with the default bootstrap password.
	hash, err := bcrypt.GenerateFromPassword([]byte(initialPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash default password: %w", err)
	}

	now := time.Now().UTC()
	master := models.Account{
		ID:           models.MasterAccountID,
		Username:     models.MasterAccountUsername,
		PasswordHash: string(hash),
		IsMaster:     true,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	s.accounts[master.ID] = master
	s.initialMasterPassword = initialPassword

	return s.saveLocked()
}

func (s *Service) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.useDB() {
		accounts, err := s.store.Accounts().List(context.Background())
		if err != nil {
			return fmt.Errorf("load accounts from db: %w", err)
		}
		s.accounts = make(map[string]models.Account, len(accounts))
		for _, a := range accounts {
			s.accounts[a.ID] = a
		}
		return nil
	}

	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open accounts file: %w", err)
	}
	defer file.Close()

	dec := json.NewDecoder(file)
	var stored []models.AccountStorage
	if err := dec.Decode(&stored); err != nil {
		return fmt.Errorf("decode accounts: %w", err)
	}

	s.accounts = make(map[string]models.Account, len(stored))
	for _, accountStorage := range stored {
		if strings.TrimSpace(accountStorage.ID) == "" {
			continue
		}
		account := accountStorage.ToAccount()
		if account.CreatedAt.IsZero() {
			account.CreatedAt = time.Now().UTC()
		}
		if account.UpdatedAt.IsZero() {
			account.UpdatedAt = account.CreatedAt
		}
		s.accounts[account.ID] = account
	}

	return nil
}

func (s *Service) saveLocked() error {
	if s.useDB() {
		return s.syncToDB()
	}

	// Convert to storage format (includes password hash)
	storage := make([]models.AccountStorage, 0, len(s.accounts))
	for _, account := range s.accounts {
		storage = append(storage, account.ToStorage())
	}

	sort.Slice(storage, func(i, j int) bool {
		if storage[i].IsMaster != storage[j].IsMaster {
			return storage[i].IsMaster
		}
		return storage[i].CreatedAt.Before(storage[j].CreatedAt)
	})

	tmp := s.path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create accounts temp file: %w", err)
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := enc.Encode(storage); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("encode accounts: %w", err)
	}

	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync accounts: %w", err)
	}

	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close accounts temp file: %w", err)
	}

	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace accounts file: %w", err)
	}

	return nil
}

// syncToDB writes the full in-memory accounts state to PostgreSQL.
func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		// Get existing DB state to detect deletes
		existing, err := tx.Accounts().List(ctx)
		if err != nil {
			return err
		}
		dbIDs := make(map[string]bool, len(existing))
		for _, a := range existing {
			dbIDs[a.ID] = true
		}
		// Upsert all in-memory accounts
		for _, a := range s.accounts {
			acct := a
			if dbIDs[a.ID] {
				if err := tx.Accounts().Update(ctx, &acct); err != nil {
					return err
				}
			} else {
				if err := tx.Accounts().Create(ctx, &acct); err != nil {
					return err
				}
			}
			delete(dbIDs, a.ID)
		}
		// Delete accounts removed from memory
		for id := range dbIDs {
			if err := tx.Accounts().Delete(ctx, id); err != nil {
				return err
			}
		}
		return nil
	})
}
