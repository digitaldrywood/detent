-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $$
DECLARE
    idx_valid boolean;
    idx_ready boolean;
BEGIN
    SELECT i.indisvalid, i.indisready
      INTO idx_valid, idx_ready
      FROM pg_index i
      JOIN pg_class c ON c.oid = i.indexrelid
     WHERE i.indrelid = 'leases'::regclass
       AND c.relname = 'leases_runner_expired_latest_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        DROP INDEX leases_runner_expired_latest_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS leases_runner_expired_latest_idx
    ON leases (organization_id, runner_id, expires_at DESC)
    WHERE runner_id IS NOT NULL AND (released_at IS NULL OR release_reason = 'expired');
-- +goose StatementBegin
DO $$
DECLARE
    idx_valid boolean;
    idx_ready boolean;
BEGIN
    SELECT i.indisvalid, i.indisready
      INTO idx_valid, idx_ready
      FROM pg_index i
      JOIN pg_class c ON c.oid = i.indexrelid
     WHERE i.indrelid = 'leases'::regclass
       AND c.relname = 'leases_runner_expired_latest_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'leases_runner_expired_latest_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS leases_runner_expired_latest_idx;
RESET lock_timeout;
