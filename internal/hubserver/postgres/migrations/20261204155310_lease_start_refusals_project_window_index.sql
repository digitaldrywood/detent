-- +goose Up
CREATE INDEX lease_start_refusals_project_window_idx
    ON lease_start_refusals (organization_id, project_id, refused_at DESC, fencing_token DESC);

-- +goose Down
DROP INDEX lease_start_refusals_project_window_idx;
