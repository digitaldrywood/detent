-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $$
DECLARE
    idx_valid boolean;
    idx_ready boolean;
    idx_table regclass;
    idx_def text;
BEGIN
    SELECT i.indisvalid, i.indisready, i.indrelid, pg_get_indexdef(i.indexrelid)
      INTO idx_valid, idx_ready, idx_table, idx_def
      FROM pg_index i
      JOIN pg_class c ON c.oid = i.indexrelid
      JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = current_schema()
       AND c.relname = 'runner_sessions_unreaped_workers_idx';
    IF FOUND THEN
        IF NOT idx_valid OR NOT idx_ready
           OR idx_table <> 'runner_sessions'::regclass
           OR idx_def NOT LIKE '%(organization_id, project_id, id)%'
           OR idx_def NOT LIKE '%worker_reaped_at IS NULL%'
           OR idx_def NOT LIKE '%worker_pid > 0%'
           OR idx_def NOT LIKE '%completed_at IS NULL%' THEN
            DROP INDEX runner_sessions_unreaped_workers_idx;
        END IF;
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
      JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = current_schema()
       AND c.relname = 'runner_sessions_unreaped_workers_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'runner_sessions_unreaped_workers_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS runner_sessions_unreaped_workers_idx;
RESET lock_timeout;
