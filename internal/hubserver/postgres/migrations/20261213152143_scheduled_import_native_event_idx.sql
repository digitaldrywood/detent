-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS collaboration_events_scheduled_import_native_idx;
CREATE INDEX CONCURRENTLY collaboration_events_scheduled_import_native_idx
    ON collaboration_events (organization_id, project_id, work_item_id, sequence)
    WHERE (type NOT IN ('issue.created', 'comment.imported', 'github.imported') AND NOT (type = 'comment.created' AND actor_kind = 'integration'))
       OR (type = 'github.imported' AND to_state <> '');
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS collaboration_events_scheduled_import_native_idx;
RESET lock_timeout;
