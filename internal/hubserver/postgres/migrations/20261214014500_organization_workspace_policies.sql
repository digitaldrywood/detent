-- +goose Up
CREATE TABLE organization_workspace_policies (
 organization_id text NOT NULL,
 enabled boolean NOT NULL,
 request_timeout_ns bigint NOT NULL,
 retain_after_run_ns bigint NOT NULL,
 idle_timeout_ns bigint NOT NULL,
 max_lifetime_ns bigint NOT NULL,
 plan_max_open integer NOT NULL,
 person_max_open integer NOT NULL,
 relay_memory_bytes bigint NOT NULL,
 files_deny text[] NOT NULL DEFAULT '{}',
 terminal_enabled boolean NOT NULL,
 terminal_isolation text NOT NULL DEFAULT '',
 terminal_record boolean,
 PRIMARY KEY (organization_id)
);
ALTER TABLE organization_workspace_policies OWNER TO detent_migration;
REVOKE ALL ON organization_workspace_policies FROM PUBLIC,detent_platform;
GRANT SELECT,INSERT,UPDATE,DELETE ON organization_workspace_policies TO detent_runtime,detent_runtime_v2;
ALTER TABLE organization_workspace_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE organization_workspace_policies FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON organization_workspace_policies TO detent_runtime,detent_runtime_v2,detent_migration,detent_migration_v2
 USING (organization_id=NULLIF(current_setting('detent.organization_id',true),''))
 WITH CHECK (organization_id=NULLIF(current_setting('detent.organization_id',true),''));

-- +goose Down
DROP TABLE organization_workspace_policies;
