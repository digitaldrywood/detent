-- +goose Up
CREATE TABLE report_activity_typical_rollups (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    window_days integer NOT NULL DEFAULT 7 CHECK (window_days > 0),
    lane_name text NOT NULL,
    sample_count integer NOT NULL DEFAULT 0 CHECK (sample_count >= 0),
    seconds_sum double precision NOT NULL DEFAULT 0 CHECK (seconds_sum >= 0),
    p50_seconds double precision NOT NULL DEFAULT 0 CHECK (p50_seconds >= 0),
    p90_seconds double precision NOT NULL DEFAULT 0 CHECK (p90_seconds >= 0),
    partial boolean NOT NULL DEFAULT false,
    refreshed_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id, window_days, lane_name)
);
ALTER TABLE report_activity_typical_rollups ENABLE ROW LEVEL SECURITY;
ALTER TABLE report_activity_typical_rollups FORCE ROW LEVEL SECURITY;
REVOKE ALL ON report_activity_typical_rollups FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON report_activity_typical_rollups TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON report_activity_typical_rollups TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON report_activity_typical_rollups TO detent_platform USING (true) WITH CHECK (true);

-- +goose Down
DROP TABLE report_activity_typical_rollups;
