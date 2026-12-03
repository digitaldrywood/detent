-- +goose Up
CREATE TABLE report_shipped_rollups (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    shipped_1h integer NOT NULL DEFAULT 0 CHECK (shipped_1h >= 0),
    shipped_4h integer NOT NULL DEFAULT 0 CHECK (shipped_4h >= 0),
    shipped_24h integer NOT NULL DEFAULT 0 CHECK (shipped_24h >= 0),
    refreshed_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id)
);
ALTER TABLE report_shipped_rollups ENABLE ROW LEVEL SECURITY;
ALTER TABLE report_shipped_rollups FORCE ROW LEVEL SECURITY;
REVOKE ALL ON report_shipped_rollups FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON report_shipped_rollups TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON report_shipped_rollups TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON report_shipped_rollups TO detent_platform USING (true) WITH CHECK (true);

-- +goose Down
DROP TABLE report_shipped_rollups;
