-- +goose Up
-- +goose StatementBegin
ALTER TABLE runner_problem_reports
    DROP CONSTRAINT IF EXISTS runner_problem_reports_code_check;

ALTER TABLE runner_problem_reports
    ADD CONSTRAINT runner_problem_reports_code_check
    CHECK (code IN (
        'tier_unavailable',
        'backend_missing',
        'backend_probe_failed',
        'host_service_unreachable',
        'settings_invalid',
        'keep_awake_failed',
        'settings_rejected',
        'version_unsupported',
        'policy_mismatch',
        'update_applied_not_running',
        'platform_incompatible',
        'tool_missing'
    ));
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DELETE FROM runner_problem_reports
WHERE code IN ('platform_incompatible', 'tool_missing');

ALTER TABLE runner_problem_reports
    DROP CONSTRAINT IF EXISTS runner_problem_reports_code_check;

ALTER TABLE runner_problem_reports
    ADD CONSTRAINT runner_problem_reports_code_check
    CHECK (code IN (
        'tier_unavailable',
        'backend_missing',
        'backend_probe_failed',
        'host_service_unreachable',
        'settings_invalid',
        'keep_awake_failed',
        'settings_rejected',
        'version_unsupported',
        'policy_mismatch',
        'update_applied_not_running'
    ));
-- +goose StatementEnd
