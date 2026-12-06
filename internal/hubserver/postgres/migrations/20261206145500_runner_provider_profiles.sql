-- +goose Up
CREATE TABLE runner_provider_profiles (
    organization_id text NOT NULL,
    runner_id text NOT NULL,
    backend text NOT NULL,
    position integer NOT NULL CHECK (position BETWEEN 0 AND 15),
    account_identity text NOT NULL DEFAULT '',
    billing text NOT NULL CHECK (billing IN ('subscription','api_key','unknown')),
    PRIMARY KEY (organization_id, runner_id, backend, position),
    FOREIGN KEY (organization_id, runner_id, backend) REFERENCES runner_provider_reports (organization_id, runner_id, backend) ON DELETE CASCADE
);

CREATE TABLE runner_provider_profile_usage_windows (
    organization_id text NOT NULL,
    runner_id text NOT NULL,
    backend text NOT NULL,
    profile_position integer NOT NULL CHECK (profile_position BETWEEN 0 AND 15),
    position integer NOT NULL CHECK (position BETWEEN 0 AND 7),
    kind text NOT NULL,
    percent_used double precision,
    reset_at timestamptz,
    observed_at timestamptz,
    PRIMARY KEY (organization_id, runner_id, backend, profile_position, position),
    FOREIGN KEY (organization_id, runner_id, backend, profile_position) REFERENCES runner_provider_profiles (organization_id, runner_id, backend, position) ON DELETE CASCADE
);

-- +goose StatementBegin
DO $$
DECLARE table_name text;
BEGIN
    FOREACH table_name IN ARRAY ARRAY['runner_provider_profiles','runner_provider_profile_usage_windows'] LOOP
        EXECUTE format('ALTER TABLE %I OWNER TO detent_migration', table_name);
        EXECUTE format('REVOKE ALL ON %I FROM PUBLIC, detent_platform', table_name);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO detent_runtime', table_name);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', table_name);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', table_name);
        EXECUTE format('CREATE POLICY tenant_isolation ON %I TO detent_runtime, detent_migration USING (organization_id = NULLIF(current_setting(''detent.organization_id'', true), '''')) WITH CHECK (organization_id = NULLIF(current_setting(''detent.organization_id'', true), ''''))', table_name);
    END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE runner_provider_profile_usage_windows;
DROP TABLE runner_provider_profiles;
