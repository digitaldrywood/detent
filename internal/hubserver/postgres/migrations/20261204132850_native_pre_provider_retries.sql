-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS native_pre_provider_retries (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    issue_id bigint NOT NULL,
    runner_id text NOT NULL CHECK (length(runner_id) BETWEEN 1 AND 128),
    failure_signature text NOT NULL CHECK (length(failure_signature) BETWEEN 1 AND 256),
    streak integer NOT NULL CHECK (streak >= 1),
    retry_eligible_at timestamptz NOT NULL,
    attempt_id text NOT NULL,
    fencing_token bigint NOT NULL CHECK (fencing_token > 0),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id, issue_id, runner_id),
    FOREIGN KEY (organization_id, project_id, issue_id) REFERENCES issues (organization_id, project_id, id) ON DELETE CASCADE,
    FOREIGN KEY (organization_id, attempt_id) REFERENCES native_attempts (organization_id, id) ON DELETE CASCADE
);

ALTER TABLE native_pre_provider_retries ENABLE ROW LEVEL SECURITY;
ALTER TABLE native_pre_provider_retries FORCE ROW LEVEL SECURITY;
REVOKE ALL ON native_pre_provider_retries FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON native_pre_provider_retries TO detent_runtime;
DROP POLICY IF EXISTS tenant_isolation ON native_pre_provider_retries;
CREATE POLICY tenant_isolation ON native_pre_provider_retries TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));

ALTER TABLE native_attempts
    ADD COLUMN IF NOT EXISTS retry_attempt integer,
    ADD COLUMN IF NOT EXISTS retry_eligible_at timestamptz,
    ADD COLUMN IF NOT EXISTS retry_signature text;

ALTER TABLE native_attempts DROP CONSTRAINT IF EXISTS native_attempt_retry_receipt_valid;
ALTER TABLE native_attempts
    ADD CONSTRAINT native_attempt_retry_receipt_valid CHECK (
        (retry_attempt IS NULL AND retry_eligible_at IS NULL AND retry_signature IS NULL)
        OR (retry_attempt >= 1 AND retry_eligible_at IS NOT NULL AND retry_signature IS NOT NULL AND length(retry_signature) BETWEEN 1 AND 256)
    );

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE native_attempts DROP CONSTRAINT IF EXISTS native_attempt_retry_receipt_valid;
ALTER TABLE native_attempts
    DROP COLUMN IF EXISTS retry_signature,
    DROP COLUMN IF EXISTS retry_eligible_at,
    DROP COLUMN IF EXISTS retry_attempt;

DROP TABLE IF EXISTS native_pre_provider_retries;
