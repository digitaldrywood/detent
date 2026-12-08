-- +goose Up
CREATE TABLE lease_start_refusals (
    organization_id text NOT NULL,
    project_id text NOT NULL CHECK (btrim(project_id) <> ''),
    lease_id text NOT NULL CHECK (btrim(lease_id) <> ''),
    fencing_token bigint NOT NULL CHECK (fencing_token > 0),
    issue_id bigint NOT NULL,
    work_item_id text NOT NULL CHECK (btrim(work_item_id) <> ''),
    runner_id text NOT NULL CHECK (btrim(runner_id) <> ''),
    stage text NOT NULL CHECK (stage IN ('admission', 'dispatch', 'provider_start', 'work_attempt_start', 'start_transition', 'workspace')),
    signature text NOT NULL CHECK (signature ~ '^[a-z0-9][a-z0-9_.:-]{0,127}$'),
    refused_at timestamptz NOT NULL,
    evidence_id text NOT NULL CHECK (btrim(evidence_id) <> ''),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (organization_id, lease_id),
    UNIQUE (organization_id, fencing_token),
    UNIQUE (organization_id, evidence_id),
    FOREIGN KEY (organization_id, lease_id) REFERENCES leases (organization_id, lease_id) ON DELETE CASCADE,
    FOREIGN KEY (organization_id, issue_id) REFERENCES issues (organization_id, id) ON DELETE CASCADE
);

CREATE INDEX lease_start_refusals_item_idx
    ON lease_start_refusals (organization_id, project_id, issue_id, refused_at DESC, fencing_token DESC);

ALTER TABLE lease_start_refusals ENABLE ROW LEVEL SECURITY;
ALTER TABLE lease_start_refusals FORCE ROW LEVEL SECURITY;
REVOKE ALL ON lease_start_refusals FROM PUBLIC;
GRANT SELECT, INSERT, DELETE ON lease_start_refusals TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON lease_start_refusals TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON lease_start_refusals TO detent_platform USING (true) WITH CHECK (true);

-- +goose Down
DROP TABLE lease_start_refusals;
