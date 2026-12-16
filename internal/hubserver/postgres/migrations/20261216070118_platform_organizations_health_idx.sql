-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
CREATE INDEX CONCURRENTLY IF NOT EXISTS organizations_ready_id_idx
    ON platform.organizations (id)
    WHERE state = 'ready';
CREATE INDEX CONCURRENTLY IF NOT EXISTS organizations_pending_state_idx
    ON platform.organizations (id)
    WHERE state NOT IN ('ready', 'failed', 'disabled', 'deleting', 'deleted');
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS platform.organizations_pending_state_idx;
DROP INDEX CONCURRENTLY IF EXISTS platform.organizations_ready_id_idx;
RESET lock_timeout;
