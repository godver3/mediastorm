package client_settings

import (
	"context"
	"fmt"

	"novastream/internal/datastore"
	"novastream/models"
)

func (s *Service) syncToDB() error {
	ctx := context.Background()
	return s.store.WithTx(ctx, func(tx *datastore.Tx) error {
		clients, err := tx.Clients().List(ctx)
		if err != nil {
			return fmt.Errorf("list clients before syncing client settings: %w", err)
		}
		validClientIDs := make(map[string]struct{}, len(clients))
		for _, client := range clients {
			validClientIDs[client.ID] = struct{}{}
		}

		users, err := tx.Users().List(ctx)
		if err != nil {
			return fmt.Errorf("list users before syncing client settings: %w", err)
		}
		validUserIDs := make(map[string]struct{}, len(users))
		for _, user := range users {
			validUserIDs[user.ID] = struct{}{}
		}
		s.pruneInvalidSettingsLocked(validClientIDs, validUserIDs)

		existing, err := tx.ClientSettings().List(ctx)
		if err != nil {
			return err
		}
		dbKeys := make(map[string]bool, len(existing))
		for id := range existing {
			dbKeys[id] = true
		}
		for key, settings := range s.settings {
			clientID, userID, ok := models.SplitClientSettingsKey(key)
			if !ok {
				// Skip legacy keys that cannot be written without a user
				continue
			}
			cs := settings
			if err := tx.ClientSettings().Upsert(ctx, clientID, userID, &cs); err != nil {
				return err
			}
			delete(dbKeys, key)
		}
		for key := range dbKeys {
			clientID, userID, ok := models.SplitClientSettingsKey(key)
			if !ok {
				continue
			}
			if err := tx.ClientSettings().Delete(ctx, clientID, userID); err != nil {
				return err
			}
		}
		return nil
	})
}
