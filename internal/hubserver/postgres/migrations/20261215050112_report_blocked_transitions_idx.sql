-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS collaboration_events_report_blocked_transitions_idx;
CREATE INDEX CONCURRENTLY collaboration_events_report_blocked_transitions_idx
    ON collaboration_events (organization_id, recorded_at, project_id, work_item_id, sequence)
    INCLUDE (from_state, to_state)
    WHERE type = 'workflow.transitioned' AND (from_state = 'Blocked' OR to_state = 'Blocked');
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS collaboration_events_report_blocked_transitions_idx;
RESET lock_timeout;
