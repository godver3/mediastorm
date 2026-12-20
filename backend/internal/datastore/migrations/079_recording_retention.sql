-- +goose Up
-- Recording retention: a rule says which of its recordings are kept (the
-- server's default keep, all, the latest N, N days, until watched, until the
-- space is needed). Every recording carries a copy of its rule's keep and
-- the rule's ID as its keep group, so deleting the rule (rule_id is ON
-- DELETE SET NULL) neither makes keep-all recordings deletable nor loses the
-- group "latest N" counts in.
-- 'default' (existing and new rules, and their recordings) follows the
-- server's default keep, which starts as keep all. Deleting a rule gives
-- its recordings the keep that applied then, so they no longer follow it.
-- Single recordings (no keep group) keep all and cannot follow the default.
ALTER TABLE recording_rules
    ADD COLUMN IF NOT EXISTS keep_mode TEXT NOT NULL DEFAULT 'default',
    ADD COLUMN IF NOT EXISTS keep_n INTEGER NOT NULL DEFAULT 0;
ALTER TABLE recording_rules ALTER COLUMN keep_mode SET DEFAULT 'default';
ALTER TABLE recording_rules DROP CONSTRAINT IF EXISTS recording_rules_keep_check;
ALTER TABLE recording_rules ADD CONSTRAINT recording_rules_keep_check
    CHECK (keep_mode IN ('default', 'all', 'latest', 'days', 'watched', 'space') AND keep_n BETWEEN 0 AND 1000);

ALTER TABLE recordings
    ADD COLUMN IF NOT EXISTS keep_mode TEXT NOT NULL DEFAULT 'all',
    ADD COLUMN IF NOT EXISTS keep_n INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS keep_group TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS protected BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS watched_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_played_at TIMESTAMPTZ;
ALTER TABLE recordings DROP CONSTRAINT IF EXISTS recordings_keep_check;
ALTER TABLE recordings ADD CONSTRAINT recordings_keep_check
    CHECK (keep_mode IN ('default', 'all', 'latest', 'days', 'watched', 'space') AND keep_n BETWEEN 0 AND 1000
        AND (keep_mode <> 'default' OR keep_group <> ''));

-- A rule's recordings follow its keep, the default.
UPDATE recordings SET keep_group = rule_id, keep_mode = 'default', keep_n = 0
WHERE rule_id IS NOT NULL AND keep_group = '';

CREATE INDEX IF NOT EXISTS idx_recordings_keep_group
    ON recordings(keep_group, start_at DESC)
    WHERE output_path <> '';

-- Best effort: recordings their owner already played to 90 % count as
-- watched (progress item IDs contain the recording ID).
UPDATE recordings r
SET watched_at = p.updated_at
FROM playback_progress p
WHERE r.watched_at IS NULL
  AND p.user_id = r.user_id
  AND p.percent_watched >= 90
  AND strpos(p.item_id, r.id) > 0;

-- +goose Down
DROP INDEX IF EXISTS idx_recordings_keep_group;
ALTER TABLE recordings DROP CONSTRAINT IF EXISTS recordings_keep_check;
ALTER TABLE recordings
    DROP COLUMN IF EXISTS last_played_at,
    DROP COLUMN IF EXISTS watched_at,
    DROP COLUMN IF EXISTS protected,
    DROP COLUMN IF EXISTS keep_group,
    DROP COLUMN IF EXISTS keep_n,
    DROP COLUMN IF EXISTS keep_mode;
ALTER TABLE recording_rules DROP CONSTRAINT IF EXISTS recording_rules_keep_check;
ALTER TABLE recording_rules
    DROP COLUMN IF EXISTS keep_n,
    DROP COLUMN IF EXISTS keep_mode;
