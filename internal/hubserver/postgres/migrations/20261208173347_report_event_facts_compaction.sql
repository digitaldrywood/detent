-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
ALTER TABLE report_attempt_facts
    ADD COLUMN IF NOT EXISTS events_compacted boolean NOT NULL DEFAULT false;
GRANT DELETE ON report_event_facts TO detent_runtime, detent_platform;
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
       AND c.relname = 'report_attempt_facts_uncompacted_idx';
    IF FOUND THEN
        IF NOT idx_valid OR NOT idx_ready
           OR idx_table <> 'report_attempt_facts'::regclass
           OR idx_def NOT LIKE '%(organization_id, attempt_id)%'
           OR idx_def NOT LIKE '%NOT events_compacted%' THEN
            DROP INDEX report_attempt_facts_uncompacted_idx;
        END IF;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS report_attempt_facts_uncompacted_idx
    ON report_attempt_facts (organization_id, attempt_id)
    WHERE NOT events_compacted;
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
       AND c.relname = 'report_attempt_facts_uncompacted_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'report_attempt_facts_uncompacted_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS report_attempt_facts_uncompacted_idx;
REVOKE DELETE ON report_event_facts FROM detent_runtime, detent_platform;
ALTER TABLE report_attempt_facts
    DROP COLUMN IF EXISTS events_compacted;
RESET lock_timeout;
