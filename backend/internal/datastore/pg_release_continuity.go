package datastore

import (
	"context"
	"fmt"
	"time"
)

// ReleaseContinuityRecord is the release a profile last got for a series.
type ReleaseContinuityRecord struct {
	UserID       string
	TitleID      string
	ReleaseTitle string
	RecordedAt   time.Time
}

type pgReleaseContinuityRepo struct {
	pool DB
}

// Put stores the record unless a newer one is already stored for the key.
func (r *pgReleaseContinuityRepo) Put(ctx context.Context, rec ReleaseContinuityRecord) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO release_continuity (user_id, title_id, release_title, recorded_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id, title_id) DO UPDATE SET
			release_title = EXCLUDED.release_title,
			recorded_at = EXCLUDED.recorded_at
		WHERE release_continuity.recorded_at <= EXCLUDED.recorded_at`,
		rec.UserID, rec.TitleID, rec.ReleaseTitle, rec.RecordedAt)
	if err != nil {
		return fmt.Errorf("put release continuity: %w", err)
	}
	return nil
}

// ListRecent returns up to limit records, newest first.
func (r *pgReleaseContinuityRepo) ListRecent(ctx context.Context, limit int) ([]ReleaseContinuityRecord, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT user_id, title_id, release_title, recorded_at
		FROM release_continuity ORDER BY recorded_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list release continuity: %w", err)
	}
	defer rows.Close()
	var out []ReleaseContinuityRecord
	for rows.Next() {
		var rec ReleaseContinuityRecord
		if err := rows.Scan(&rec.UserID, &rec.TitleID, &rec.ReleaseTitle, &rec.RecordedAt); err != nil {
			return nil, fmt.Errorf("scan release continuity: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// PruneOldest keeps the newest keep records and deletes the rest.
func (r *pgReleaseContinuityRepo) PruneOldest(ctx context.Context, keep int) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM release_continuity WHERE (user_id, title_id) NOT IN (
			SELECT user_id, title_id FROM release_continuity ORDER BY recorded_at DESC LIMIT $1)`, keep)
	if err != nil {
		return 0, fmt.Errorf("prune release continuity: %w", err)
	}
	return tag.RowsAffected(), nil
}
