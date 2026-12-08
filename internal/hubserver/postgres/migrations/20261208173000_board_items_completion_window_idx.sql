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
     WHERE i.indrelid = 'native_board_items'::regclass
       AND c.relname = 'native_board_items_completion_window_idx';
    IF FOUND AND (NOT idx_valid OR NOT idx_ready) THEN
        SET LOCAL lock_timeout = '5s';
        DROP INDEX native_board_items_completion_window_idx;
    END IF;
END
$$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS native_board_items_completion_window_idx
    ON native_board_items (organization_id, project_id, closed_at)
    INCLUDE (state, archived, actor_principal_id, work_item_id)
    WHERE page_ready
      AND terminal
      AND state IN ('Done', 'Cancelled')
      AND closed_at IS NOT NULL
      AND NOT ('detent:workspace' = ANY (coalesce(page_labels, '{}'::text[])));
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
     WHERE i.indrelid = 'native_board_items'::regclass
       AND c.relname = 'native_board_items_completion_window_idx';
    IF NOT FOUND OR NOT idx_valid OR NOT idx_ready THEN
        RAISE EXCEPTION 'native_board_items_completion_window_idx is missing or invalid';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS native_board_items_completion_window_idx;
