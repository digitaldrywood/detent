-- +goose Up
ALTER TABLE runner_provider_reports
    ADD COLUMN account_state text NOT NULL DEFAULT '';

ALTER TABLE provider_reservations
    ADD COLUMN account_state text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE provider_reservations
    DROP COLUMN account_state;

ALTER TABLE runner_provider_reports
    DROP COLUMN account_state;
