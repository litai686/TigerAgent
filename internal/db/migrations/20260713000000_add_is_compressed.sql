-- +goose Up
ALTER TABLE messages ADD COLUMN is_compressed INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE messages DROP COLUMN is_compressed;
