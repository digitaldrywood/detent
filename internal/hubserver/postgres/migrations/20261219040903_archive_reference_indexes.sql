-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
CREATE INDEX CONCURRENTLY IF NOT EXISTS attempt_diffs_archive_idx ON attempt_diffs (organization_id, archive_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS team_thread_posts_body_archive_idx ON team_thread_posts (organization_id, body_archive_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS conversation_content_objects_archive_idx ON conversation_content_objects (organization_id, archive_id);
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (
  SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
  WHERE c.relnamespace='public'::regnamespace
  AND c.relname IN ('attempt_diffs_archive_idx', 'team_thread_posts_body_archive_idx', 'conversation_content_objects_archive_idx')
  AND (NOT i.indisvalid OR NOT i.indisready)
 ) THEN RAISE EXCEPTION 'Archive reference index requires repair'; END IF;
END $$;
-- +goose StatementEnd
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS conversation_content_objects_archive_idx;
DROP INDEX CONCURRENTLY IF EXISTS team_thread_posts_body_archive_idx;
DROP INDEX CONCURRENTLY IF EXISTS attempt_diffs_archive_idx;
RESET lock_timeout;
