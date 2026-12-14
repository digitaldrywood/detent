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
       AND c.relname = 'leases_report_runner_window_cov_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        DROP INDEX leases_report_runner_window_cov_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS leases_report_runner_window_cov_idx
    ON leases (organization_id, machine_id, expires_at, lease_id)
    INCLUDE (acquired_at, released_at, issue_id);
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
       AND c.relname = 'leases_report_runner_window_cov_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'leases_report_runner_window_cov_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS leases_report_runner_window_idx;
RESET lock_timeout;

-- +goose Down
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
       AND c.relname = 'leases_report_runner_window_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        DROP INDEX leases_report_runner_window_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS leases_report_runner_window_idx
    ON leases (organization_id, machine_id, expires_at, lease_id)
    INCLUDE (acquired_at, released_at);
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
       AND c.relname = 'leases_report_runner_window_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'leases_report_runner_window_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS leases_report_runner_window_cov_idx;
RESET lock_timeout;
