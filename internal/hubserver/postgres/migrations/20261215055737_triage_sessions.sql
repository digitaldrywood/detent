-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE triage_sessions (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    id text NOT NULL CHECK (id <> '' AND octet_length(id) <= 128),
    title text NOT NULL CHECK (title <> '' AND octet_length(title) <= 256),
    source_kind text NOT NULL CHECK (source_kind IN ('local_ai', 'luna', 'manual')),
    status text NOT NULL CHECK (status IN ('waiting', 'active', 'completed', 'archived')),
    created_by_principal_id text NOT NULL DEFAULT '' CHECK (octet_length(created_by_principal_id) <= 256),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id, id),
    FOREIGN KEY (organization_id, project_id)
        REFERENCES projects (organization_id, id)
        ON DELETE CASCADE
);

CREATE INDEX triage_sessions_project_status_updated_idx
    ON triage_sessions (organization_id, project_id, status, updated_at DESC, id DESC);

CREATE TABLE triage_session_items (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    session_id text NOT NULL,
    work_item_id text NOT NULL,
    bucket_key text NOT NULL CHECK (bucket_key <> '' AND octet_length(bucket_key) <= 128),
    bucket_label text NOT NULL CHECK (bucket_label <> '' AND octet_length(bucket_label) <= 256),
    bucket_order integer NOT NULL DEFAULT 0,
    item_order integer NOT NULL DEFAULT 0,
    ai_summary text NOT NULL DEFAULT '' CHECK (octet_length(ai_summary) <= 2048),
    ai_recommendation text NOT NULL DEFAULT 'none' CHECK (ai_recommendation IN ('todo', 'backlog', 'cancel', 'transfer', 'none')),
    ai_rationale text NOT NULL DEFAULT '' CHECK (octet_length(ai_rationale) <= 2048),
    ai_target_project_id text NOT NULL DEFAULT '' CHECK (octet_length(ai_target_project_id) <= 256),
    staged_action text NOT NULL DEFAULT 'none' CHECK (staged_action IN ('todo', 'backlog', 'cancel', 'transfer', 'none')),
    staged_target_project_id text NOT NULL DEFAULT '' CHECK (octet_length(staged_target_project_id) <= 256),
    staged_priority smallint CHECK (staged_priority IS NULL OR (staged_priority >= 0 AND staged_priority <= 3)),
    staged_note text NOT NULL DEFAULT '' CHECK (octet_length(staged_note) <= 2048),
    decision_origin text NOT NULL DEFAULT 'none' CHECK (decision_origin IN ('ai_proposed', 'user_edited', 'none')),
    applied_at timestamptz,
    last_error_code text NOT NULL DEFAULT '' CHECK (octet_length(last_error_code) <= 128),
    last_error_message text NOT NULL DEFAULT '' CHECK (octet_length(last_error_message) <= 1024),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id, session_id, work_item_id),
    FOREIGN KEY (organization_id, project_id, session_id)
        REFERENCES triage_sessions (organization_id, project_id, id)
        ON DELETE CASCADE,
    FOREIGN KEY (organization_id, project_id, work_item_id)
        REFERENCES issues (organization_id, project_id, native_id)
        ON DELETE CASCADE
);

CREATE INDEX triage_session_items_order_idx
    ON triage_session_items (organization_id, project_id, session_id, bucket_order ASC, bucket_key ASC, item_order ASC, work_item_id ASC);

ALTER TABLE triage_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE triage_sessions FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE, DELETE ON triage_sessions TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON triage_sessions TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON triage_sessions TO detent_platform USING (true) WITH CHECK (true);

ALTER TABLE triage_session_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE triage_session_items FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE, DELETE ON triage_session_items TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON triage_session_items TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON triage_session_items TO detent_platform USING (true) WITH CHECK (true);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TABLE triage_session_items;
DROP TABLE triage_sessions;
