-- +goose Up
-- A recording whose padding was changed after it was scheduled keeps that
-- padding: its rule's later expansions and padding changes leave it alone.
ALTER TABLE recordings ADD COLUMN IF NOT EXISTS padding_custom BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE recordings DROP COLUMN IF EXISTS padding_custom;
