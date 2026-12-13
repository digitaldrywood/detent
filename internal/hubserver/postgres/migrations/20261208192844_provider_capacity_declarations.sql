-- +goose Up
CREATE TABLE provider_capacity_declarations (
    organization_id text NOT NULL,
    backend text NOT NULL,
    provider text NOT NULL,
    account_alias text NOT NULL DEFAULT '',
    shared_account_alias text NOT NULL DEFAULT '',
    max_concurrent integer NOT NULL DEFAULT 0 CHECK (max_concurrent BETWEEN 0 AND 10000),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, backend)
);

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE provider_capacity_declarations OWNER TO detent_migration;
    REVOKE ALL ON provider_capacity_declarations FROM PUBLIC, detent_platform;
    GRANT SELECT, INSERT, UPDATE, DELETE ON provider_capacity_declarations TO detent_runtime;
    ALTER TABLE provider_capacity_declarations ENABLE ROW LEVEL SECURITY;
    ALTER TABLE provider_capacity_declarations FORCE ROW LEVEL SECURITY;
    CREATE POLICY tenant_isolation ON provider_capacity_declarations TO detent_runtime, detent_migration
        USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
        WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
END $$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE provider_capacity_declarations;
