package datastore

import (
	"context"
	"fmt"
	"novastream/models"
	"strings"
	"time"
)

// ApplyRuleKeep gives every recording of a rule's keep group the rule's keep.
func (r *pgRecordingRepo) ApplyRuleKeep(ctx context.Context, ruleID string, keep models.RecordingKeep) (int64, error) {
	ruleID = strings.TrimSpace(ruleID)
	if ruleID == "" {
		return 0, nil
	}
	keep = storedKeep(keep)
	tag, err := r.pool.Exec(ctx, `
		UPDATE recordings
		SET keep_mode = $2, keep_n = $3
		WHERE keep_group = $1 AND (keep_mode <> $2 OR keep_n <> $3)`, ruleID, string(keep.Mode), keep.N)
	if err != nil {
		return 0, fmt.Errorf("apply rule keep: %w", err)
	}
	return tag.RowsAffected(), nil
}

// SetProtected protects a recording from automatic deletion, or lifts that.
func (r *pgRecordingRepo) SetProtected(ctx context.Context, id string, protected bool) error {
	if _, err := r.pool.Exec(ctx, `UPDATE recordings SET protected = $2 WHERE id = $1`, id, protected); err != nil {
		return fmt.Errorf("set recording protected: %w", err)
	}
	return nil
}

// NotePlayback records that the recording's owner played it at at, and
// watched it to the end when watched and the recording is finished (the
// first time counts). Another profile's playback changes nothing: it
// reports false.
func (r *pgRecordingRepo) NotePlayback(ctx context.Context, id, userID string, at time.Time, watched bool) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE recordings
		SET last_played_at = GREATEST(COALESCE(last_played_at, $3), $3),
		    watched_at = CASE WHEN $4 AND status IN ('completed', 'failed', 'cancelled')
		                      THEN COALESCE(watched_at, $3) ELSE watched_at END
		WHERE id = $1 AND user_id = $2`, id, userID, at, watched)
	if err != nil {
		return false, fmt.Errorf("note recording playback: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkWatched marks a recording watched at at (an earlier mark stays).
func (r *pgRecordingRepo) MarkWatched(ctx context.Context, id string, at time.Time) error {
	if _, err := r.pool.Exec(ctx, `UPDATE recordings SET watched_at = COALESCE(watched_at, $2) WHERE id = $1`, id, at); err != nil {
		return fmt.Errorf("mark recording watched: %w", err)
	}
	return nil
}

// ClearWatched marks a recording unwatched.
func (r *pgRecordingRepo) ClearWatched(ctx context.Context, id string) error {
	if _, err := r.pool.Exec(ctx, `UPDATE recordings SET watched_at = NULL WHERE id = $1`, id); err != nil {
		return fmt.Errorf("clear recording watched: %w", err)
	}
	return nil
}

// ListRetentionCandidates lists every recording with a file, of all
// profiles: what retention may delete, and what counts toward the space
// recordings take.
func (r *pgRecordingRepo) ListRetentionCandidates(ctx context.Context) ([]models.Recording, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, user_id, COALESCE(rule_id, ''), schedule_key, type, status, channel_id, tvg_id, channel_name, title, description,
		       source_url, start_at, end_at, padding_before_seconds, padding_after_seconds,
		       output_path, output_size_bytes, actual_start_at, actual_end_at, error, created_at, updated_at, guide, padding_custom,
		       keep_mode, keep_n, keep_group, protected, watched_at, last_played_at
		FROM recordings
		WHERE output_path <> ''
		ORDER BY keep_group, start_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("list retention candidates: %w", err)
	}
	defer rows.Close()
	var out []models.Recording
	for rows.Next() {
		recording, err := scanRecording(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *recording)
	}
	return out, rows.Err()
}
