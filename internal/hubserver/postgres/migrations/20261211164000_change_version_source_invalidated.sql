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
DECLARE org text;
BEGIN
 org := COALESCE(NEW.organization_id, OLD.organization_id);
 INSERT INTO public.organization_claim_watermarks(organization_id, watermark)
 VALUES (org, 1)
 ON CONFLICT (organization_id) DO UPDATE SET watermark = public.organization_claim_watermarks.watermark + 1;
 RETURN COALESCE(NEW, OLD);
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER projects_bump_claim_watermark
 AFTER INSERT OR UPDATE ON projects
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

CREATE TRIGGER issues_bump_claim_watermark
 AFTER INSERT OR UPDATE ON issues
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

CREATE TRIGGER queue_entries_bump_claim_watermark
 AFTER INSERT OR UPDATE OR DELETE ON queue_entries
 FOR EACH ROW EXECUTE FUNCTION bump_claim_watermark();

ALTER TABLE queue_entries ADD COLUMN list_state TEXT GENERATED ALWAYS AS (lower(btrim(state))) STORED;
ALTER TABLE queue_entries ADD COLUMN list_lane INTEGER GENERATED ALWAYS AS (CASE WHEN lower(btrim(state))='merging' THEN 0 WHEN lower(btrim(state))='rework' THEN 1 WHEN lower(btrim(state))='in progress' THEN 2 ELSE 3 END) STORED;
ALTER TABLE queue_entries ADD COLUMN dispatch_wait_since TIMESTAMPTZ;

-- +goose StatementBegin
CREATE FUNCTION sync_queue_entry_dispatch_wait_from_facts() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
BEGIN
 UPDATE public.queue_entries
 SET dispatch_wait_since = NEW.dispatch_wait_since
 WHERE organization_id = NEW.organization_id AND project_id = NEW.project_id AND scope = NEW.project_id AND work_item_id = NEW.work_item_id
  AND dispatch_wait_since IS DISTINCT FROM NEW.dispatch_wait_since;
 RETURN NEW;
END;
$$;

CREATE FUNCTION sync_queue_entry_dispatch_wait_on_insert() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
BEGIN
 IF NEW.scope = NEW.project_id AND NEW.dispatch_wait_since IS NULL THEN
  SELECT f.dispatch_wait_since INTO NEW.dispatch_wait_since
  FROM public.issue_claim_facts f
  WHERE f.organization_id = NEW.organization_id AND f.project_id = NEW.project_id AND f.work_item_id = NEW.work_item_id;
 END IF;
 RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER issue_claim_facts_sync_dispatch_wait
 AFTER INSERT OR UPDATE OF dispatch_wait_since ON issue_claim_facts
 FOR EACH ROW EXECUTE FUNCTION sync_queue_entry_dispatch_wait_from_facts();

CREATE TRIGGER queue_entries_sync_dispatch_wait
 BEFORE INSERT ON queue_entries
 FOR EACH ROW EXECUTE FUNCTION sync_queue_entry_dispatch_wait_on_insert();

CREATE INDEX queue_entries_org_shortlist_seek_idx ON queue_entries (
 organization_id,
 list_lane,
 list_priority,
 created_at,
 list_rank,
 project_id,
 work_item_id
) WHERE scope = project_id;

CREATE INDEX queue_entries_org_state_seek_idx ON queue_entries (
 organization_id,
 list_state,
 list_priority,
 created_at,
 list_rank,
 project_id,
 work_item_id
) WHERE scope = project_id;

CREATE INDEX queue_entries_org_aged_seek_idx ON queue_entries (
 organization_id,
 list_lane,
 list_priority,
 created_at,
 list_rank,
 project_id,
 work_item_id
) WHERE scope = project_id AND dispatch_wait_since IS NOT NULL;

ALTER TABLE issue_labels ADD COLUMN list_label TEXT GENERATED ALWAYS AS (lower(btrim(label))) STORED;

CREATE INDEX issue_labels_org_label_seek_idx ON issue_labels (
 organization_id,
 list_label,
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
ALTER TABLE issue_labels DROP COLUMN IF EXISTS list_label;
DROP INDEX IF EXISTS queue_entries_org_aged_seek_idx;
DROP INDEX IF EXISTS queue_entries_org_state_seek_idx;
DROP INDEX IF EXISTS queue_entries_org_shortlist_seek_idx;
DROP TRIGGER IF EXISTS queue_entries_sync_dispatch_wait ON queue_entries;
DROP TRIGGER IF EXISTS issue_claim_facts_sync_dispatch_wait ON issue_claim_facts;
DROP FUNCTION IF EXISTS sync_queue_entry_dispatch_wait_on_insert();
DROP FUNCTION IF EXISTS sync_queue_entry_dispatch_wait_from_facts();
ALTER TABLE queue_entries DROP COLUMN IF EXISTS dispatch_wait_since;
ALTER TABLE queue_entries DROP COLUMN IF EXISTS list_lane;
ALTER TABLE queue_entries DROP COLUMN IF EXISTS list_state;
DROP TRIGGER IF EXISTS queue_entries_bump_claim_watermark ON queue_entries;
DROP TRIGGER IF EXISTS issues_bump_claim_watermark ON issues;
DROP TRIGGER IF EXISTS projects_bump_claim_watermark ON projects;
DROP FUNCTION IF EXISTS bump_claim_watermark();
DROP TABLE IF EXISTS organization_claim_watermarks;
DROP TABLE IF EXISTS change_version_source_invalidations;
