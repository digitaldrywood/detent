-- +goose Up
ALTER TABLE runner_local_checks
    ADD COLUMN backend_ids text[] NOT NULL DEFAULT '{}',
    ADD COLUMN backend_kinds text[] NOT NULL DEFAULT '{}',
    ADD COLUMN backend_sign_in_statuses text[] NOT NULL DEFAULT '{}';

ALTER TABLE project_onboarding_pages
    ADD COLUMN page_runners_item_local_checks_value_backend_sign_in_item_id text[] NOT NULL DEFAULT '{}',
    ADD COLUMN page_runners_item_local_checks_value_backend_sign_in_item_kind text[] NOT NULL DEFAULT '{}',
    ADD COLUMN page_runners_item_local_checks_value_backend_s_605ef26c606d9b86 text[] NOT NULL DEFAULT '{}',
    ADD COLUMN page_runners_item_local_checks_value_backend_sign_in bigint[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE project_onboarding_pages
    DROP COLUMN page_runners_item_local_checks_value_backend_sign_in_item_id,
    DROP COLUMN page_runners_item_local_checks_value_backend_sign_in_item_kind,
    DROP COLUMN page_runners_item_local_checks_value_backend_s_605ef26c606d9b86,
    DROP COLUMN page_runners_item_local_checks_value_backend_sign_in;

ALTER TABLE runner_local_checks
    DROP COLUMN backend_ids,
    DROP COLUMN backend_kinds,
    DROP COLUMN backend_sign_in_statuses;
