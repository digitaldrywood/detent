-- +goose Up
SET LOCAL lock_timeout = '5s';
CREATE TABLE archive_retirement_candidates (
 organization_id text NOT NULL REFERENCES organizations(organization_id) ON DELETE CASCADE,
 object_key text NOT NULL CHECK (object_key<>''),
 recorded_at timestamptz NOT NULL,
 PRIMARY KEY (organization_id,object_key)
);
CREATE INDEX archive_retirement_candidates_order_idx ON archive_retirement_candidates (organization_id,recorded_at,object_key);
ALTER TABLE archive_retirement_candidates ENABLE ROW LEVEL SECURITY;
ALTER TABLE archive_retirement_candidates FORCE ROW LEVEL SECURITY;
GRANT SELECT,INSERT,UPDATE,DELETE ON archive_retirement_candidates TO detent_runtime,detent_platform;
CREATE POLICY tenant_isolation ON archive_retirement_candidates TO detent_runtime,detent_migration
 USING (organization_id=NULLIF(current_setting('detent.organization_id',true),''))
 WITH CHECK (organization_id=NULLIF(current_setting('detent.organization_id',true),''));
CREATE POLICY platform_access ON archive_retirement_candidates TO detent_platform USING(true) WITH CHECK(true);
ALTER TABLE storage_conversion_cursors DROP CONSTRAINT storage_conversion_cursors_family_check;
ALTER TABLE storage_conversion_cursors ADD CONSTRAINT storage_conversion_cursors_family_check CHECK (family IN ('runs','versions','evidence','search','core-work-events','issue-archives','issue-archive-retirement','issue-retention','archive-retirement')) NOT VALID;
ALTER TABLE storage_conversion_cursors VALIDATE CONSTRAINT storage_conversion_cursors_family_check;

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM storage_conversion_cursors WHERE family='archive-retirement') OR EXISTS (SELECT 1 FROM archive_retirement_candidates) THEN
        RAISE EXCEPTION 'archive retirement progress requires an explicit export before rollback';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE storage_conversion_cursors DROP CONSTRAINT storage_conversion_cursors_family_check;
ALTER TABLE storage_conversion_cursors ADD CONSTRAINT storage_conversion_cursors_family_check CHECK (family IN ('runs','versions','evidence','search','core-work-events','issue-archives','issue-archive-retirement','issue-retention')) NOT VALID;
ALTER TABLE storage_conversion_cursors VALIDATE CONSTRAINT storage_conversion_cursors_family_check;
DROP TABLE archive_retirement_candidates;
