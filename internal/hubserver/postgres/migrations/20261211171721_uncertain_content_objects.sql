-- +goose Up
SET LOCAL lock_timeout = '5s';
CREATE TABLE hub_uncertain_content_objects (
 organization_id text NOT NULL REFERENCES organizations(organization_id) ON DELETE CASCADE,
 object_key text NOT NULL CHECK (object_key<>''),
 sha256 text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
 compressed_bytes bigint NOT NULL CHECK (compressed_bytes>0 AND compressed_bytes<=33554432),
 uncompressed_bytes bigint NOT NULL CHECK (uncompressed_bytes>0 AND uncompressed_bytes<=33554432),
 codec text NOT NULL CHECK (codec<>''),
 schema_version integer NOT NULL CHECK (schema_version>0),
 kind text NOT NULL CHECK (kind<>''),
 retention text NOT NULL CHECK (retention<>''),
 binding_id text NOT NULL DEFAULT '',
 customer_owned boolean NOT NULL DEFAULT false,
 owner_token text NOT NULL DEFAULT '',
 recorded_at timestamptz NOT NULL,
 PRIMARY KEY (organization_id,object_key)
);
ALTER TABLE hub_uncertain_content_objects ENABLE ROW LEVEL SECURITY;
ALTER TABLE hub_uncertain_content_objects FORCE ROW LEVEL SECURITY;
GRANT SELECT,INSERT,UPDATE,DELETE ON hub_uncertain_content_objects TO detent_runtime,detent_platform;
CREATE POLICY tenant_isolation ON hub_uncertain_content_objects TO detent_runtime,detent_migration
 USING (organization_id=NULLIF(current_setting('detent.organization_id',true),''))
 WITH CHECK (organization_id=NULLIF(current_setting('detent.organization_id',true),''));
CREATE POLICY platform_access ON hub_uncertain_content_objects TO detent_platform USING(true) WITH CHECK(true);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TABLE hub_uncertain_content_objects;
