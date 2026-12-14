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
     WHERE i.indrelid = 'cost_sources'::regclass
       AND c.relname = 'cost_sources_report_attempt_cov_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        SET LOCAL lock_timeout = '5s';
        DROP INDEX cost_sources_report_attempt_cov_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS cost_sources_report_attempt_cov_idx
    ON cost_sources (organization_id, resource_id, source_key)
    INCLUDE (project_id, revision)
    WHERE bucket = 'runner_api';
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
     WHERE i.indrelid = 'cost_sources'::regclass
       AND c.relname = 'cost_sources_report_attempt_cov_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'cost_sources_report_attempt_cov_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS cost_sources_report_attempt_idx;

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
     WHERE i.indrelid = 'cost_sources'::regclass
       AND c.relname = 'cost_sources_report_attempt_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        SET LOCAL lock_timeout = '5s';
        DROP INDEX cost_sources_report_attempt_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS cost_sources_report_attempt_idx
    ON cost_sources (organization_id, resource_id, source_key)
    WHERE bucket = 'runner_api';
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
     WHERE i.indrelid = 'cost_sources'::regclass
       AND c.relname = 'cost_sources_report_attempt_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'cost_sources_report_attempt_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS cost_sources_report_attempt_cov_idx;
