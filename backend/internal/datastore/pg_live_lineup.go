package datastore

import (
	"context"
	"encoding/json"
	"fmt"

	"novastream/services/livelineup"
)

type pgLiveLineupRepo struct{ pool DB }

// LiveLineups returns the Live TV lineup store.
func (ds *DataStore) LiveLineups() livelineup.Store {
	return &pgLiveLineupRepo{pool: ds.pool}
}

func (r *pgLiveLineupRepo) ListLineups(ctx context.Context) (map[livelineup.Scope]*livelineup.Document, error) {
	rows, err := r.pool.Query(ctx, `SELECT scope_type, scope_id, data FROM live_lineups`)
	if err != nil {
		return nil, fmt.Errorf("list live lineups: %w", err)
	}
	defer rows.Close()
	out := make(map[livelineup.Scope]*livelineup.Document)
	for rows.Next() {
		var scope livelineup.Scope
		var data []byte
		if err := rows.Scan(&scope.Type, &scope.ID, &data); err != nil {
			return nil, err
		}
		var doc livelineup.Document
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("decode live lineup %s: %w", scope, err)
		}
		out[scope] = &doc
	}
	return out, rows.Err()
}

func (r *pgLiveLineupRepo) PutLineup(ctx context.Context, scope livelineup.Scope, doc *livelineup.Document, updatedBy string) error {
	data, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode live lineup: %w", err)
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO live_lineups (scope_type, scope_id, data, updated_by, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (scope_type, scope_id)
		DO UPDATE SET data = EXCLUDED.data, updated_by = EXCLUDED.updated_by, updated_at = NOW()`,
		scope.Type, scope.ID, data, updatedBy)
	if err != nil {
		return fmt.Errorf("put live lineup: %w", err)
	}
	return nil
}

func (r *pgLiveLineupRepo) DeleteLineup(ctx context.Context, scope livelineup.Scope) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM live_lineups WHERE scope_type=$1 AND scope_id=$2`, scope.Type, scope.ID); err != nil {
		return fmt.Errorf("delete live lineup: %w", err)
	}
	return nil
}
