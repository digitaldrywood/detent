-- +goose Up
ALTER TABLE project_settings
    ADD COLUMN paused boolean NOT NULL DEFAULT false,
    ADD COLUMN pause_reason text NOT NULL DEFAULT '',
    ADD COLUMN paused_at timestamptz,
    ADD COLUMN pause_exit_at timestamptz,
    ADD COLUMN pause_exit_issue_id text,
    ADD CONSTRAINT project_settings_pause_state_check CHECK (
        (NOT paused AND pause_reason = '' AND paused_at IS NULL AND pause_exit_at IS NULL AND pause_exit_issue_id IS NULL)
        OR
        (paused AND paused_at IS NOT NULL)
    ),
    ADD CONSTRAINT project_settings_pause_exit_issue_fk
        FOREIGN KEY (organization_id, project_id, pause_exit_issue_id)
        REFERENCES issues (organization_id, project_id, native_id)
        ON DELETE SET NULL (pause_exit_issue_id);

CREATE INDEX project_settings_paused_exit_idx
    ON project_settings (organization_id, project_id)
    WHERE paused AND (pause_exit_at IS NOT NULL OR pause_exit_issue_id IS NOT NULL);

-- +goose Down
DROP INDEX project_settings_paused_exit_idx;
ALTER TABLE project_settings
    DROP CONSTRAINT project_settings_pause_exit_issue_fk,
    DROP CONSTRAINT project_settings_pause_state_check,
    DROP COLUMN pause_exit_issue_id,
    DROP COLUMN pause_exit_at,
    DROP COLUMN paused_at,
    DROP COLUMN pause_reason,
    DROP COLUMN paused;
