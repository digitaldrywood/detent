-- +goose Up
SET LOCAL lock_timeout = '2s';
ALTER TABLE remote_check_jobs
    ADD COLUMN IF NOT EXISTS output_bytes BIGINT NOT NULL DEFAULT 0 CHECK (output_bytes >= 0);

-- +goose Down
SET LOCAL lock_timeout = '2s';
ALTER TABLE remote_check_jobs
    DROP COLUMN IF EXISTS output_bytes;
