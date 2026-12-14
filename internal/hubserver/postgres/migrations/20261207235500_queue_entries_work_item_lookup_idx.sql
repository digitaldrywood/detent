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
     WHERE i.indrelid = 'queue_entries'::regclass
       AND c.relname = 'queue_entries_work_item_lookup_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        SET LOCAL lock_timeout = '5s';
        DROP INDEX queue_entries_work_item_lookup_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS queue_entries_work_item_lookup_idx
    ON queue_entries (organization_id, project_id, work_item_id, scope)
    INCLUDE (rank, priority_override);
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
     WHERE i.indrelid = 'queue_entries'::regclass
       AND c.relname = 'queue_entries_work_item_lookup_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'queue_entries_work_item_lookup_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS queue_entries_work_item_lookup_idx;
