-- +goose Up
CREATE TABLE runner_lifecycle_process_fences (
 organization_id text NOT NULL,
 runner_id text NOT NULL,
 process_id text NOT NULL CHECK (process_id <> ''),
 accepted_through_sequence bigint NOT NULL DEFAULT 0 CHECK (accepted_through_sequence >= 0),
 refused_through_sequence bigint NOT NULL DEFAULT 0 CHECK (refused_through_sequence >= 0),
 start_refused boolean NOT NULL DEFAULT false,
 CHECK (accepted_through_sequence > 0 OR refused_through_sequence > 0),
 CHECK (NOT start_refused OR refused_through_sequence >= 1),
 PRIMARY KEY(organization_id,runner_id,process_id),
 FOREIGN KEY(organization_id,runner_id) REFERENCES runner_identities(organization_id,runner_id) ON DELETE CASCADE
);
ALTER TABLE runner_lifecycle_process_fences OWNER TO detent_migration;
REVOKE ALL ON runner_lifecycle_process_fences FROM PUBLIC,detent_platform;
GRANT SELECT,INSERT,UPDATE,DELETE ON runner_lifecycle_process_fences TO detent_runtime;
ALTER TABLE runner_lifecycle_process_fences ENABLE ROW LEVEL SECURITY;
ALTER TABLE runner_lifecycle_process_fences FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON runner_lifecycle_process_fences TO detent_runtime,detent_migration
 USING(organization_id=NULLIF(current_setting('detent.organization_id',true),''))
 WITH CHECK(organization_id=NULLIF(current_setting('detent.organization_id',true),''));

ALTER TABLE runner_lifecycle_transitions
 ADD COLUMN pre_start_refusal boolean NOT NULL DEFAULT false CHECK (NOT pre_start_refusal OR refusal_slot IS NOT NULL);

-- +goose Down
ALTER TABLE runner_lifecycle_transitions
 DROP COLUMN pre_start_refusal;
DROP TABLE runner_lifecycle_process_fences;
