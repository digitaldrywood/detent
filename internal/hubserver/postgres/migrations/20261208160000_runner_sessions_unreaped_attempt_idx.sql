-- +goose NO TRANSACTION
-- +goose Up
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
     WHERE i.indrelid = 'runner_sessions'::regclass
       AND c.relname = 'runner_sessions_unreaped_attempt_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        SET LOCAL lock_timeout = '5s';
        DROP INDEX runner_sessions_unreaped_attempt_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_sessions_unreaped_attempt_idx
    ON runner_sessions (organization_id, project_id, attempt_id, id)
    WHERE worker_reaped_at IS NULL AND (worker_pid > 0 OR completed_at IS NULL);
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
     WHERE i.indrelid = 'runner_sessions'::regclass
       AND c.relname = 'runner_sessions_unreaped_attempt_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'runner_sessions_unreaped_attempt_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS runner_sessions_unreaped_workers_idx;

-- +goose Down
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
     WHERE i.indrelid = 'runner_sessions'::regclass
       AND c.relname = 'runner_sessions_unreaped_workers_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        SET LOCAL lock_timeout = '5s';
        DROP INDEX runner_sessions_unreaped_workers_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS runner_sessions_unreaped_workers_idx
    ON runner_sessions (organization_id, project_id, id)
    WHERE worker_reaped_at IS NULL AND (worker_pid > 0 OR completed_at IS NULL);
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
     WHERE i.indrelid = 'runner_sessions'::regclass
       AND c.relname = 'runner_sessions_unreaped_workers_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'runner_sessions_unreaped_workers_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS runner_sessions_unreaped_attempt_idx;
