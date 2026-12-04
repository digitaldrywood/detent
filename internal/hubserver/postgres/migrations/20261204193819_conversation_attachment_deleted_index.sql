-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_attachments_deleted_idx ON conversation_attachments
 (organization_id, deleted_at, id) WHERE message_id IS NULL AND deleted_at IS NOT NULL AND content_attachment_id IS NOT NULL;
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (
  SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname='conversation_attachments_deleted_idx'
  AND (NOT i.indisvalid OR NOT i.indisready)
 ) THEN RAISE EXCEPTION 'Conversation attachment deleted index requires repair'; END IF;
END $$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS conversation_attachments_deleted_idx;
RESET lock_timeout;
