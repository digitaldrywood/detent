-- +goose Up
ALTER TABLE project_onboarding_pages
    ADD COLUMN page_runners_item_runner_check_only boolean[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE project_onboarding_pages
    DROP COLUMN page_runners_item_runner_check_only;
