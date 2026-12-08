-- +goose Up
CREATE TABLE runner_lifecycle_receipts (
 organization_id text NOT NULL,
 runner_id text NOT NULL,
 receipt_slot smallint NOT NULL CHECK (receipt_slot BETWEEN 0 AND 63),
 process_id text NOT NULL CHECK (process_id <> ''),
 sequence bigint NOT NULL CHECK (sequence > 0),
 report_digest text NOT NULL CHECK (report_digest <> ''),
 PRIMARY KEY(organization_id,runner_id,receipt_slot),
 FOREIGN KEY(organization_id,runner_id) REFERENCES runner_identities(organization_id,runner_id) ON DELETE CASCADE
);
ALTER TABLE runner_lifecycle_receipts OWNER TO detent_migration;
REVOKE ALL ON runner_lifecycle_receipts FROM PUBLIC,detent_platform;
GRANT SELECT,INSERT,UPDATE,DELETE ON runner_lifecycle_receipts TO detent_runtime;
ALTER TABLE runner_lifecycle_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE runner_lifecycle_receipts FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON runner_lifecycle_receipts TO detent_runtime,detent_migration
 USING(organization_id=NULLIF(current_setting('detent.organization_id',true),''))
 WITH CHECK(organization_id=NULLIF(current_setting('detent.organization_id',true),''));

-- +goose Down
DROP TABLE runner_lifecycle_receipts;
