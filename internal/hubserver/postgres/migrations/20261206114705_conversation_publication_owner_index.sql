-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
CREATE INDEX CONCURRENTLY IF NOT EXISTS archive_object_owners_publication_created_idx ON archive_object_owners
 (organization_id, created_at, archive_id, owner_id) WHERE owner_kind IN ('conversation-publication', 'conversation-upload');
CREATE INDEX CONCURRENTLY IF NOT EXISTS archive_objects_org_sha256_idx ON archive_objects
 (organization_id, sha256, created_at, id);
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (
  SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname IN ('archive_object_owners_publication_created_idx', 'archive_objects_org_sha256_idx')
  AND (NOT i.indisvalid OR NOT i.indisready)
 ) THEN RAISE EXCEPTION 'Archive object index requires repair'; END IF;
END $$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS archive_objects_org_sha256_idx;
DROP INDEX CONCURRENTLY IF EXISTS archive_object_owners_publication_created_idx;
RESET lock_timeout;
