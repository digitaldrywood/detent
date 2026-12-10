-- +goose Up
CREATE TABLE runner_lifecycle_evicted_sequences (
 organization_id text NOT NULL,
 runner_id text NOT NULL,
 process_id text NOT NULL CHECK (process_id <> ''),
 kind text NOT NULL CHECK (kind IN ('accepted','refused')),
 start_sequence bigint NOT NULL CHECK (start_sequence >= 1),
 end_sequence bigint NOT NULL CHECK (end_sequence >= start_sequence),
 CHECK (kind <> 'refused' OR end_sequence = start_sequence),
 PRIMARY KEY(organization_id,runner_id,process_id,kind,start_sequence),
 FOREIGN KEY(organization_id,runner_id) REFERENCES runner_identities(organization_id,runner_id) ON DELETE CASCADE
);
ALTER TABLE runner_lifecycle_evicted_sequences OWNER TO detent_migration;
REVOKE ALL ON runner_lifecycle_evicted_sequences FROM PUBLIC,detent_platform;
GRANT SELECT,INSERT,UPDATE,DELETE ON runner_lifecycle_evicted_sequences TO detent_runtime;
ALTER TABLE runner_lifecycle_evicted_sequences ENABLE ROW LEVEL SECURITY;
ALTER TABLE runner_lifecycle_evicted_sequences FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON runner_lifecycle_evicted_sequences TO detent_runtime,detent_migration
 USING(organization_id=NULLIF(current_setting('detent.organization_id',true),''))
 WITH CHECK(organization_id=NULLIF(current_setting('detent.organization_id',true),''));

ALTER TABLE runner_lifecycle_process_fences
 DROP COLUMN accepted_sequences,
 DROP COLUMN refused_sequences;

-- +goose Down
ALTER TABLE runner_lifecycle_process_fences
 ADD COLUMN refused_sequences int8multirange NOT NULL DEFAULT '{}'::int8multirange,
 ADD COLUMN accepted_sequences int8multirange NOT NULL DEFAULT '{}'::int8multirange;
DROP TABLE runner_lifecycle_evicted_sequences;
