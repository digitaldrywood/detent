-- +goose Up
ALTER TABLE runner_provider_reports
    ADD COLUMN account_identity text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE runner_provider_reports
    DROP COLUMN account_identity;
