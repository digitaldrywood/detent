-- +goose Up
CREATE TABLE change_version_source_invalidations (
 organization_id TEXT NOT NULL,
 change_id TEXT NOT NULL,
 version_id TEXT NOT NULL,
 invalidated_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (organization_id, change_id, version_id),
 FOREIGN KEY (organization_id, change_id, version_id) REFERENCES change_versions (organization_id, change_id, id) ON DELETE CASCADE
);

ALTER TABLE change_version_source_invalidations ENABLE ROW LEVEL SECURITY;
ALTER TABLE change_version_source_invalidations FORCE ROW LEVEL SECURITY;
REVOKE ALL ON change_version_source_invalidations FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON change_version_source_invalidations TO detent_runtime, detent_runtime_v2, detent_platform;
CREATE POLICY tenant_isolation ON change_version_source_invalidations TO detent_runtime, detent_runtime_v2, detent_migration, detent_migration_v2
 USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
 WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON change_version_source_invalidations TO detent_platform USING (true) WITH CHECK (true);

CREATE SEQUENCE claim_watermark_seq;
GRANT USAGE, SELECT ON SEQUENCE claim_watermark_seq TO detent_runtime, detent_runtime_v2, detent_migration, detent_migration_v2, detent_platform;

CREATE TABLE organization_claim_watermarks (
 organization_id TEXT PRIMARY KEY REFERENCES organizations(organization_id) ON DELETE CASCADE,
 watermark BIGINT NOT NULL DEFAULT 0
);

ALTER TABLE organization_claim_watermarks ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON organization_claim_watermarks FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON organization_claim_watermarks TO detent_runtime, detent_runtime_v2, detent_migration, detent_migration_v2, detent_platform;
CREATE POLICY tenant_isolation ON organization_claim_watermarks TO detent_runtime, detent_runtime_v2, detent_migration, detent_migration_v2
 USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
 WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON organization_claim_watermarks TO detent_platform USING (true) WITH CHECK (true);

-- +goose StatementBegin
CREATE FUNCTION bump_claim_watermark() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
BEGIN
 INSERT INTO public.organization_claim_watermarks(organization_id, watermark)
 VALUES (NEW.organization_id, nextval('public.claim_watermark_seq'))
 ON CONFLICT (organization_id) DO UPDATE SET watermark = GREATEST(public.organization_claim_watermarks.watermark, EXCLUDED.watermark);
 RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER projects_bump_claim_watermark
 AFTER INSERT OR UPDATE ON projects
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

CREATE TRIGGER issues_bump_claim_watermark
 AFTER INSERT OR UPDATE ON issues
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

CREATE INDEX queue_entries_org_shortlist_seek_idx ON queue_entries (
 organization_id,
 (CASE WHEN lower(trim(state))='merging' THEN 0 WHEN lower(trim(state))='rework' THEN 1 WHEN lower(trim(state))='in progress' THEN 2 ELSE 3 END),
 list_priority,
 created_at,
 list_rank,
 project_id,
 work_item_id
) WHERE scope = project_id;

ALTER TABLE queue_entries ADD COLUMN list_state TEXT GENERATED ALWAYS AS (lower(btrim(state))) STORED;

CREATE INDEX queue_entries_org_state_seek_idx ON queue_entries (
 organization_id,
 list_state,
 list_priority,
 created_at,
 list_rank,
 project_id,
 work_item_id
) WHERE scope = project_id;

CREATE INDEX issue_labels_org_label_seek_idx ON issue_labels (
 organization_id,
 lower(btrim(label)),
 project_id,
 work_item_id
);

CREATE INDEX issue_claim_facts_org_dispatch_wait_idx ON issue_claim_facts (
 organization_id,
 dispatch_wait_since,
 project_id,
 work_item_id
) WHERE dispatch_wait_since IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS issue_claim_facts_org_dispatch_wait_idx;
DROP INDEX IF EXISTS issue_labels_org_label_seek_idx;
DROP INDEX IF EXISTS queue_entries_org_state_seek_idx;
ALTER TABLE queue_entries DROP COLUMN IF EXISTS list_state;
DROP INDEX IF EXISTS queue_entries_org_shortlist_seek_idx;
DROP TRIGGER IF EXISTS issues_bump_claim_watermark ON issues;
DROP TRIGGER IF EXISTS projects_bump_claim_watermark ON projects;
DROP FUNCTION IF EXISTS bump_claim_watermark();
DROP TABLE IF EXISTS organization_claim_watermarks;
DROP SEQUENCE IF EXISTS claim_watermark_seq;
DROP TABLE IF EXISTS change_version_source_invalidations;
