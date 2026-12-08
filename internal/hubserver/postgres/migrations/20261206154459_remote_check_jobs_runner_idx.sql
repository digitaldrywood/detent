-- +goose Up
CREATE INDEX remote_check_jobs_runner_served_idx
    ON remote_check_jobs (organization_id, claimed_by_runner_id)
    WHERE claimed_by_runner_id <> ''
      AND (status = 'running' OR (status IN ('completed', 'failed') AND failure_attribution <> 'instance'));

-- +goose Down
DROP INDEX remote_check_jobs_runner_served_idx;
