-- +goose Up
CREATE INDEX remote_check_jobs_project_window_idx
    ON remote_check_jobs (organization_id, project_id, created_at DESC, job_id DESC);

-- +goose Down
DROP INDEX remote_check_jobs_project_window_idx;
