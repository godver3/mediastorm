-- +goose Up
-- Live TV lineups: which categories and channels are shown, their names and
-- order, as sparse overrides per level. scope_type is 'server' (scope_id ''),
-- 'account' or 'profile'; a level without a row follows the level above.
CREATE TABLE IF NOT EXISTS live_lineups (
    scope_type TEXT NOT NULL,
    scope_id TEXT NOT NULL DEFAULT '',
    data JSONB NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (scope_type, scope_id)
);

-- +goose Down
DROP TABLE IF EXISTS live_lineups;
