-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (
  SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname='attachments_expiring_retention_idx'
  AND NOT i.indisvalid
 ) THEN
  DROP INDEX IF EXISTS public.attachments_expiring_retention_idx;
 END IF;
END $$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS attachments_expiring_retention_idx
    ON attachments (organization_id, created_at, id)
    WHERE kind='attachment' AND NOT customer_owned AND storage_binding_id='' AND pending_content IS NULL AND object_key IN ('','orgs/' || organization_id || '/attachments/' || id)
      AND deleted_at IS NULL AND object_deleted_at IS NULL AND retention_class='expiring' AND work_item_id IS NOT NULL;
-- +goose StatementBegin
DO $$ BEGIN
 IF (
  SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname='attachments_expiring_retention_idx'
  AND i.indisvalid
 ) <> 1 THEN
  RAISE EXCEPTION 'invalid index attachments_expiring_retention_idx';
 END IF;
END $$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS attachments_expiring_retention_idx;
RESET lock_timeout;
