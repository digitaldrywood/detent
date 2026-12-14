-- +goose Up
ALTER TABLE runner_identities
    ADD COLUMN antigravity_home text NOT NULL DEFAULT '';

ALTER TABLE project_onboarding_pages
    ADD COLUMN page_runners_item_runner_antigravity_home text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE project_onboarding_pages
    DROP COLUMN page_runners_item_runner_antigravity_home;

ALTER TABLE runner_identities
    DROP COLUMN antigravity_home;
