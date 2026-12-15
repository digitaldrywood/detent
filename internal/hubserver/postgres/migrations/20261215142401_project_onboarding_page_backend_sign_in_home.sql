-- +goose Up
ALTER TABLE project_onboarding_pages
    ADD COLUMN page_runners_item_local_checks_value_backend_sign_in_item_home text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE project_onboarding_pages
    DROP COLUMN page_runners_item_local_checks_value_backend_sign_in_item_home;
