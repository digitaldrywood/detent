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

CREATE INDEX queue_entries_org_shortlist_seek_idx ON queue_entries (
 organization_id,
 (CASE WHEN lower(trim(state))='merging' THEN 0 WHEN lower(trim(state))='rework' THEN 1 WHEN lower(trim(state))='in progress' THEN 2 ELSE 3 END),
 list_priority,
 created_at,
 list_rank,
 project_id,
 work_item_id
) WHERE scope = project_id;

CREATE INDEX issue_claim_facts_org_dispatch_wait_idx ON issue_claim_facts (
 organization_id,
 dispatch_wait_since,
 project_id,
 work_item_id
) WHERE dispatch_wait_since IS NOT NULL;

CREATE INDEX native_board_sequences_org_seq_idx ON native_board_sequences (
 organization_id,
 sequence DESC,
 project_id DESC
);

CREATE INDEX projects_org_revision_watermark_idx ON projects (
 organization_id,
 content_settings_revision DESC,
 created_at DESC,
 id DESC
);

-- +goose Down
DROP INDEX IF EXISTS projects_org_revision_watermark_idx;
DROP INDEX IF EXISTS native_board_sequences_org_seq_idx;
DROP INDEX IF EXISTS issue_claim_facts_org_dispatch_wait_idx;
DROP INDEX IF EXISTS queue_entries_org_shortlist_seek_idx;
DROP TABLE IF EXISTS change_version_source_invalidations;
