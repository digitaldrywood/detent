-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS native_attempts_report_project_updated_idx;
CREATE INDEX CONCURRENTLY native_attempts_report_project_updated_idx
    ON native_attempts (organization_id, project_id, updated_at DESC, id DESC);
DROP INDEX CONCURRENTLY IF EXISTS collaboration_events_report_project_attempt_window_idx;
CREATE INDEX CONCURRENTLY collaboration_events_report_project_attempt_window_idx
    ON collaboration_events (organization_id, project_id, recorded_at DESC, id DESC)
    WHERE attempt_id <> '' AND run_id <> '';
DROP INDEX CONCURRENTLY IF EXISTS issues_report_project_updated_idx;
CREATE INDEX CONCURRENTLY issues_report_project_updated_idx
    ON issues (organization_id, project_id, native_updated_at DESC, id DESC);
DROP INDEX CONCURRENTLY IF EXISTS issues_report_project_terminal_idx;
CREATE INDEX CONCURRENTLY issues_report_project_terminal_idx
    ON issues (organization_id, project_id, terminal_entered_at, id)
    WHERE NOT archived AND terminal_entered_at IS NOT NULL;
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS issues_report_project_terminal_idx;
DROP INDEX CONCURRENTLY IF EXISTS issues_report_project_updated_idx;
DROP INDEX CONCURRENTLY IF EXISTS collaboration_events_report_project_attempt_window_idx;
DROP INDEX CONCURRENTLY IF EXISTS native_attempts_report_project_updated_idx;
RESET lock_timeout;
