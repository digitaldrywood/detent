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
 reclaiming boolean NOT NULL DEFAULT false,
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

ALTER TABLE collaboration_events DROP CONSTRAINT collaboration_events_check;
ALTER TABLE collaboration_events ADD CONSTRAINT collaboration_events_check CHECK (
 payload_object_key = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/' || payload_sha256
 OR (
  left(payload_object_key, length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/')) = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/'
  AND right(payload_object_key, 65) = '/' || payload_sha256
  AND length(payload_object_key) = length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/') + 64 + 65
  AND substr(payload_object_key, length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/') + 1, 64) ~ '^[0-9a-f]{64}$'
 )
);
ALTER TABLE collaboration_versions DROP CONSTRAINT collaboration_versions_check;
ALTER TABLE collaboration_versions ADD CONSTRAINT collaboration_versions_check CHECK (
 payload_object_key = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/' || payload_sha256
 OR (
  left(payload_object_key, length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/')) = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/'
  AND right(payload_object_key, 65) = '/' || payload_sha256
  AND length(payload_object_key) = length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/') + 64 + 65
  AND substr(payload_object_key, length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/') + 1, 64) ~ '^[0-9a-f]{64}$'
 )
);
ALTER TABLE native_commands DROP CONSTRAINT native_commands_check;
ALTER TABLE native_commands ADD CONSTRAINT native_commands_check CHECK (
 payload_object_key = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/' || payload_sha256
 OR (
  left(payload_object_key, length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/')) = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/'
  AND right(payload_object_key, 65) = '/' || payload_sha256
  AND length(payload_object_key) = length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/') + 64 + 65
  AND substr(payload_object_key, length('orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/') + 1, 64) ~ '^[0-9a-f]{64}$'
 )
);

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE native_commands DROP CONSTRAINT native_commands_check;
ALTER TABLE native_commands ADD CONSTRAINT native_commands_check CHECK (payload_object_key = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/' || payload_sha256);
ALTER TABLE collaboration_versions DROP CONSTRAINT collaboration_versions_check;
ALTER TABLE collaboration_versions ADD CONSTRAINT collaboration_versions_check CHECK (payload_object_key = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/' || payload_sha256);
ALTER TABLE collaboration_events DROP CONSTRAINT collaboration_events_check;
ALTER TABLE collaboration_events ADD CONSTRAINT collaboration_events_check CHECK (payload_object_key = 'orgs/' || organization_id || '/blobs/sha256/' || substr(payload_sha256, 1, 2) || '/' || payload_sha256);
DROP TABLE hub_uncertain_content_objects;
