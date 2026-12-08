-- +goose Up
CREATE TABLE report_rollup_coverage (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    covered_from timestamptz NOT NULL,
    covered_to timestamptz NOT NULL,
    refreshed_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id)
);
ALTER TABLE report_rollup_coverage ENABLE ROW LEVEL SECURITY;
ALTER TABLE report_rollup_coverage FORCE ROW LEVEL SECURITY;
REVOKE ALL ON report_rollup_coverage FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON report_rollup_coverage TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON report_rollup_coverage TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON report_rollup_coverage TO detent_platform USING (true) WITH CHECK (true);

CREATE TABLE report_hourly_rollups (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    bucket_start timestamptz NOT NULL,
    filed_count integer NOT NULL DEFAULT 0 CHECK (filed_count >= 0),
    filed_people integer NOT NULL DEFAULT 0 CHECK (filed_people >= 0),
    filed_agents integer NOT NULL DEFAULT 0 CHECK (filed_agents >= 0),
    filed_automation integer NOT NULL DEFAULT 0 CHECK (filed_automation >= 0),
    filed_unknown integer NOT NULL DEFAULT 0 CHECK (filed_unknown >= 0),
    completed_count integer NOT NULL DEFAULT 0 CHECK (completed_count >= 0),
    cancelled_count integer NOT NULL DEFAULT 0 CHECK (cancelled_count >= 0),
    changes_landed integer NOT NULL DEFAULT 0 CHECK (changes_landed >= 0),
    worked_count integer NOT NULL DEFAULT 0 CHECK (worked_count >= 0),
    reworked_count integer NOT NULL DEFAULT 0 CHECK (reworked_count >= 0),
    failed_attempts integer NOT NULL DEFAULT 0 CHECK (failed_attempts >= 0),
    failed_infra integer NOT NULL DEFAULT 0 CHECK (failed_infra >= 0),
    failed_issue integer NOT NULL DEFAULT 0 CHECK (failed_issue >= 0),
    tokens bigint NOT NULL DEFAULT 0 CHECK (tokens >= 0),
    input_tokens bigint NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    cached_tokens bigint NOT NULL DEFAULT 0 CHECK (cached_tokens >= 0),
    cost_micros bigint NOT NULL DEFAULT 0 CHECK (cost_micros >= 0),
    usage_complete boolean NOT NULL DEFAULT true,
    completion_cost_micros bigint NOT NULL DEFAULT 0 CHECK (completion_cost_micros >= 0),
    completion_cost_complete boolean NOT NULL DEFAULT true,
    cycle_seconds_sum double precision NOT NULL DEFAULT 0 CHECK (cycle_seconds_sum >= 0),
    cycle_seconds_count integer NOT NULL DEFAULT 0 CHECK (cycle_seconds_count >= 0),
    cycle_b0 integer NOT NULL DEFAULT 0 CHECK (cycle_b0 >= 0),
    cycle_b1 integer NOT NULL DEFAULT 0 CHECK (cycle_b1 >= 0),
    cycle_b2 integer NOT NULL DEFAULT 0 CHECK (cycle_b2 >= 0),
    cycle_b3 integer NOT NULL DEFAULT 0 CHECK (cycle_b3 >= 0),
    cycle_b4 integer NOT NULL DEFAULT 0 CHECK (cycle_b4 >= 0),
    cycle_b5 integer NOT NULL DEFAULT 0 CHECK (cycle_b5 >= 0),
    cycle_b6 integer NOT NULL DEFAULT 0 CHECK (cycle_b6 >= 0),
    cycle_b7 integer NOT NULL DEFAULT 0 CHECK (cycle_b7 >= 0),
    cycle_b8 integer NOT NULL DEFAULT 0 CHECK (cycle_b8 >= 0),
    cycle_b9 integer NOT NULL DEFAULT 0 CHECK (cycle_b9 >= 0),
    cycle_b10 integer NOT NULL DEFAULT 0 CHECK (cycle_b10 >= 0),
    cycle_b11 integer NOT NULL DEFAULT 0 CHECK (cycle_b11 >= 0),
    cycle_b12 integer NOT NULL DEFAULT 0 CHECK (cycle_b12 >= 0),
    cycle_b13 integer NOT NULL DEFAULT 0 CHECK (cycle_b13 >= 0),
    cycle_b14 integer NOT NULL DEFAULT 0 CHECK (cycle_b14 >= 0),
    cycle_b15 integer NOT NULL DEFAULT 0 CHECK (cycle_b15 >= 0),
    refreshed_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id, bucket_start)
);
ALTER TABLE report_hourly_rollups ENABLE ROW LEVEL SECURITY;
ALTER TABLE report_hourly_rollups FORCE ROW LEVEL SECURITY;
REVOKE ALL ON report_hourly_rollups FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON report_hourly_rollups TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON report_hourly_rollups TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON report_hourly_rollups TO detent_platform USING (true) WITH CHECK (true);

CREATE TABLE report_hourly_actors (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    bucket_start timestamptz NOT NULL,
    actor_kind text NOT NULL CHECK (actor_kind IN ('runner', 'people', 'unknown')),
    actor_id text NOT NULL,
    actor_name text NOT NULL DEFAULT '',
    completed_count integer NOT NULL DEFAULT 0 CHECK (completed_count >= 0),
    PRIMARY KEY (organization_id, project_id, bucket_start, actor_kind, actor_id)
);
ALTER TABLE report_hourly_actors ENABLE ROW LEVEL SECURITY;
ALTER TABLE report_hourly_actors FORCE ROW LEVEL SECURITY;
REVOKE ALL ON report_hourly_actors FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON report_hourly_actors TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON report_hourly_actors TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON report_hourly_actors TO detent_platform USING (true) WITH CHECK (true);

-- +goose Down
DROP TABLE report_hourly_actors;
DROP TABLE report_hourly_rollups;
DROP TABLE report_rollup_coverage;
