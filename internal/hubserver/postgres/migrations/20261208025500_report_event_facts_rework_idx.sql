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
     WHERE i.indrelid = 'report_event_facts'::regclass
       AND c.relname = 'report_event_facts_rework_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        SET LOCAL lock_timeout = '5s';
        DROP INDEX report_event_facts_rework_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS report_event_facts_rework_idx
    ON report_event_facts (organization_id, event_id)
    INCLUDE (rework_class, rework_kind)
    WHERE rework_class <> '' OR rework_kind <> '';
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
     WHERE i.indrelid = 'report_event_facts'::regclass
       AND c.relname = 'report_event_facts_rework_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'report_event_facts_rework_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS report_event_facts_rework_idx;
