-- +goose Up
-- Prefer Same Release memory: the release title a profile last got (picked by
-- hand or by a series prequeue) for each series, so the next episode can
-- continue the same release line across restarts.
CREATE TABLE IF NOT EXISTS release_continuity (
    user_id TEXT NOT NULL,
    title_id TEXT NOT NULL,
    release_title TEXT NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, title_id)
);
CREATE INDEX IF NOT EXISTS idx_release_continuity_recorded_at ON release_continuity (recorded_at DESC);

-- +goose Down
DROP TABLE IF EXISTS release_continuity;
