-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
ALTER TABLE attempt_diffs ADD COLUMN IF NOT EXISTS superseded_at timestamptz;
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (
  SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname='attempt_diffs_active_item_idx'
  AND NOT i.indisvalid
 ) THEN
  DROP INDEX IF EXISTS public.attempt_diffs_active_item_idx;
 END IF;
 IF EXISTS (
  SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname='attempt_diffs_latest_active_item_idx'
  AND NOT i.indisvalid
 ) THEN
  DROP INDEX IF EXISTS public.attempt_diffs_latest_active_item_idx;
 END IF;
 IF EXISTS (
  SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname='attempt_diffs_superseded_idx'
  AND NOT i.indisvalid
 ) THEN
  DROP INDEX IF EXISTS public.attempt_diffs_superseded_idx;
 END IF;
END $$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS attempt_diffs_active_item_idx
    ON attempt_diffs (organization_id, project_id, work_item_id, source, source_id, producer_fencing_token DESC, sequence DESC, created_at DESC, id DESC)
    WHERE superseded_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS attempt_diffs_latest_active_item_idx
    ON attempt_diffs (organization_id, project_id, work_item_id, source, created_at DESC, id DESC)
    WHERE superseded_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS attempt_diffs_superseded_idx
    ON attempt_diffs (organization_id, superseded_at, id)
    WHERE superseded_at IS NOT NULL;
-- +goose StatementBegin
DO $$ BEGIN
 IF (
  SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname IN ('attempt_diffs_active_item_idx', 'attempt_diffs_latest_active_item_idx', 'attempt_diffs_superseded_idx')
  AND i.indisvalid
 ) <> 3 THEN
  RAISE EXCEPTION 'invalid attempt_diffs superseded indexes';
 END IF;
END $$;
-- +goose StatementEnd
WITH ranked AS (
    SELECT organization_id, id,
           row_number() OVER (
               PARTITION BY organization_id, project_id, work_item_id, source, source_id
               ORDER BY producer_fencing_token DESC, sequence DESC, created_at DESC, id DESC
           ) AS rn
    FROM attempt_diffs
    WHERE superseded_at IS NULL
)
UPDATE attempt_diffs d
SET superseded_at = now()
FROM ranked r
WHERE d.organization_id = r.organization_id
  AND d.id = r.id
  AND r.rn > 1
  AND d.superseded_at IS NULL;
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS attempt_diffs_superseded_idx;
DROP INDEX CONCURRENTLY IF EXISTS attempt_diffs_latest_active_item_idx;
DROP INDEX CONCURRENTLY IF EXISTS attempt_diffs_active_item_idx;
ALTER TABLE attempt_diffs DROP COLUMN IF EXISTS superseded_at;
RESET lock_timeout;
