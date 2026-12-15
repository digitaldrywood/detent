-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE work_item_decision_requests (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    work_item_id text NOT NULL,
    summary text NOT NULL CHECK (summary <> '' AND octet_length(summary) <= 512),
    question text NOT NULL CHECK (question <> '' AND octet_length(question) <= 1024),
    custom_allowed boolean NOT NULL DEFAULT true,
    requested_by_kind text NOT NULL DEFAULT '',
    requested_by_principal_id text NOT NULL DEFAULT '',
    requested_by_display_name text NOT NULL DEFAULT '',
    source_lane text NOT NULL DEFAULT '',
    attempt_id text NOT NULL DEFAULT '',
    requested_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, project_id, work_item_id),
    FOREIGN KEY (organization_id, project_id, work_item_id)
        REFERENCES issues (organization_id, project_id, native_id)
        ON DELETE CASCADE
);

CREATE TABLE work_item_decision_options (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    work_item_id text NOT NULL,
    position smallint NOT NULL CHECK (position >= 0 AND position < 4),
    label text NOT NULL CHECK (label <> '' AND octet_length(label) <= 256),
    consequence text NOT NULL CHECK (consequence <> '' AND octet_length(consequence) <= 512),
    target_state text NOT NULL CHECK (target_state IN ('Todo', 'Rework')),
    recommended boolean NOT NULL DEFAULT false,
    PRIMARY KEY (organization_id, project_id, work_item_id, position),
    FOREIGN KEY (organization_id, project_id, work_item_id)
        REFERENCES work_item_decision_requests (organization_id, project_id, work_item_id)
        ON DELETE CASCADE
);

CREATE UNIQUE INDEX work_item_decision_options_one_recommended_idx
    ON work_item_decision_options (organization_id, project_id, work_item_id)
    WHERE recommended;

ALTER TABLE work_item_decision_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE work_item_decision_requests FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE, DELETE ON work_item_decision_requests TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON work_item_decision_requests TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON work_item_decision_requests TO detent_platform USING (true) WITH CHECK (true);

ALTER TABLE work_item_decision_options ENABLE ROW LEVEL SECURITY;
ALTER TABLE work_item_decision_options FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE, DELETE ON work_item_decision_options TO detent_runtime, detent_platform;
CREATE POLICY tenant_isolation ON work_item_decision_options TO detent_runtime, detent_migration
    USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
    WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
CREATE POLICY platform_access ON work_item_decision_options TO detent_platform USING (true) WITH CHECK (true);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TABLE work_item_decision_options;
DROP TABLE work_item_decision_requests;
