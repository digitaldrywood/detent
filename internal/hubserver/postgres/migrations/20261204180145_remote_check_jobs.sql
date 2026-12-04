-- +goose Up
CREATE TABLE remote_check_jobs (
    organization_id text NOT NULL CHECK (btrim(organization_id) <> ''),
    project_id text NOT NULL CHECK (btrim(project_id) <> ''),
    job_id text NOT NULL CHECK (btrim(job_id) <> ''),
    idempotency_key text NOT NULL CHECK (btrim(idempotency_key) <> ''),
    work_item_id text NOT NULL DEFAULT '',
    head_sha text NOT NULL CHECK (btrim(head_sha) <> ''),
    base_sha text NOT NULL DEFAULT '',
    git_ref text NOT NULL DEFAULT '',
    command text NOT NULL CHECK (btrim(command) <> ''),
    required_capability text NOT NULL DEFAULT '',
    required_os text NOT NULL DEFAULT '',
    required_arch text NOT NULL DEFAULT '',
    status text NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed', 'cancelled')),
    requested_by_runner_id text NOT NULL DEFAULT '',
    claimed_by_runner_id text NOT NULL DEFAULT '',
    lease_token text NOT NULL DEFAULT '',
    lease_expires_at timestamptz,
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    max_attempts integer NOT NULL DEFAULT 2 CHECK (max_attempts > 0),
    exit_code integer,
    output_summary text NOT NULL DEFAULT '',
    output_truncated boolean NOT NULL DEFAULT false,
    artifact_id text NOT NULL DEFAULT '',
    runner_os text NOT NULL DEFAULT '',
    runner_arch text NOT NULL DEFAULT '',
    go_version text NOT NULL DEFAULT '',
    failure_attribution text NOT NULL DEFAULT '' CHECK (failure_attribution IN ('', 'source', 'instance')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (organization_id, project_id, job_id),
    UNIQUE (organization_id, project_id, idempotency_key)
);

CREATE INDEX remote_check_jobs_claimable_idx
    ON remote_check_jobs (organization_id, project_id, created_at ASC, job_id ASC)
    WHERE status IN ('queued', 'running');

CREATE INDEX remote_check_jobs_receipt_idx
    ON remote_check_jobs (organization_id, project_id, head_sha, command, runner_os, runner_arch, finished_at DESC)
    WHERE status = 'completed' AND exit_code = 0;

CREATE INDEX remote_check_jobs_org_running_idx
    ON remote_check_jobs (organization_id, claimed_by_runner_id)
    WHERE status = 'running';

ALTER TABLE remote_check_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE remote_check_jobs FORCE ROW LEVEL SECURITY;
REVOKE ALL ON remote_check_jobs FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON remote_check_jobs TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON remote_check_jobs TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON remote_check_jobs TO detent_platform USING (true) WITH CHECK (true);

-- +goose Down
DROP TABLE remote_check_jobs;
