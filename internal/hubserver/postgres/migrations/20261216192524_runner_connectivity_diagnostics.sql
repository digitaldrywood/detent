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
        'tool_missing',
        'hub_connectivity_degraded'
    ));

CREATE TABLE runner_connectivity_summaries (
    organization_id TEXT NOT NULL,
    runner_id TEXT NOT NULL,
    recent_failure_count INTEGER NOT NULL CHECK (recent_failure_count >= 0),
    longest_stall_ms BIGINT NOT NULL CHECK (longest_stall_ms >= 0),
    last_classification TEXT NOT NULL DEFAULT '' CHECK (last_classification IN ('', 'hub', 'route_to_hub', 'local_network', 'unknown')),
    last_failure_phase TEXT NOT NULL DEFAULT '' CHECK (last_failure_phase IN ('', 'dns', 'connect', 'tls', 'write_request', 'wait_first_byte', 'read_body', 'unknown')),
    last_failure_at TIMESTAMPTZ,
    last_request_id TEXT NOT NULL DEFAULT '',
    phase_dns_count INTEGER NOT NULL DEFAULT 0 CHECK (phase_dns_count >= 0),
    phase_connect_count INTEGER NOT NULL DEFAULT 0 CHECK (phase_connect_count >= 0),
    phase_tls_count INTEGER NOT NULL DEFAULT 0 CHECK (phase_tls_count >= 0),
    phase_write_request_count INTEGER NOT NULL DEFAULT 0 CHECK (phase_write_request_count >= 0),
    phase_wait_first_byte_count INTEGER NOT NULL DEFAULT 0 CHECK (phase_wait_first_byte_count >= 0),
    phase_read_body_count INTEGER NOT NULL DEFAULT 0 CHECK (phase_read_body_count >= 0),
    phase_unknown_count INTEGER NOT NULL DEFAULT 0 CHECK (phase_unknown_count >= 0),
    reported_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (organization_id, runner_id),
    FOREIGN KEY (organization_id, runner_id) REFERENCES runner_identities (organization_id, runner_id) ON DELETE CASCADE
);

ALTER TABLE runner_connectivity_summaries ENABLE ROW LEVEL SECURITY;
ALTER TABLE runner_connectivity_summaries FORCE ROW LEVEL SECURITY;

REVOKE ALL ON runner_connectivity_summaries FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON runner_connectivity_summaries TO detent_runtime, detent_platform;

CREATE POLICY tenant_isolation ON runner_connectivity_summaries TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON runner_connectivity_summaries TO detent_platform USING (true) WITH CHECK (true);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS runner_connectivity_summaries;

DELETE FROM runner_problem_reports
WHERE code = 'hub_connectivity_degraded';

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
