-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS provider_outages (
    organization_id text NOT NULL REFERENCES organizations (organization_id) ON DELETE CASCADE,
    backend_id text NOT NULL CHECK (length(backend_id) <= 128),
    backend_kind text NOT NULL CHECK (length(backend_kind) <= 128),
    provider text NOT NULL CHECK (length(provider) <= 128),
    kind text NOT NULL DEFAULT '' CHECK (length(kind) <= 128),
    reason text NOT NULL DEFAULT '' CHECK (length(reason) <= 1024),
    trigger text NOT NULL DEFAULT '' CHECK (length(trigger) <= 128),
    detected_at timestamptz NOT NULL,
    last_observed_at timestamptz NOT NULL,
    reset_at timestamptz,
    resume_at timestamptz,
    next_probe_at timestamptz,
    last_probe_at timestamptz,
    last_probe_result text NOT NULL DEFAULT '' CHECK (length(last_probe_result) <= 64),
    last_probe_detail text NOT NULL DEFAULT '' CHECK (length(last_probe_detail) <= 1024),
    probe_attempts integer NOT NULL DEFAULT 0 CHECK (probe_attempts >= 0),
    probe_claim_id text NOT NULL DEFAULT '' CHECK (length(probe_claim_id) <= 128),
    probe_issue_id text NOT NULL DEFAULT '' CHECK (length(probe_issue_id) <= 256),
    probe_runner_id text NOT NULL DEFAULT '' CHECK (length(probe_runner_id) <= 128),
    probe_lease_id text NOT NULL DEFAULT '' CHECK (length(probe_lease_id) <= 128),
    probe_fencing_token bigint NOT NULL DEFAULT 0 CHECK (probe_fencing_token >= 0),
    probe_claimed_at timestamptz,
    probe_expires_at timestamptz,
    quota_read_unsupported boolean NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, backend_id, backend_kind, provider),
    CHECK (backend_id <> '' OR backend_kind <> '' OR provider <> ''),
    CHECK (probe_issue_id = '' OR (probe_expires_at IS NOT NULL AND probe_claim_id <> ''))
);

CREATE INDEX IF NOT EXISTS provider_outages_lease_idx
    ON provider_outages (organization_id, probe_lease_id, probe_fencing_token)
    WHERE probe_lease_id <> '';

ALTER TABLE provider_outages ENABLE ROW LEVEL SECURITY;
ALTER TABLE provider_outages FORCE ROW LEVEL SECURITY;
REVOKE ALL ON provider_outages FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON provider_outages TO detent_runtime;
DROP POLICY IF EXISTS tenant_isolation ON provider_outages;
CREATE POLICY tenant_isolation ON provider_outages TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS provider_outages;
