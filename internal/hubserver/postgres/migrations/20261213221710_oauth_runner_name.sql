-- +goose Up
ALTER TABLE platform.oauth_grants ADD COLUMN runner_name TEXT;

-- +goose Down
ALTER TABLE platform.oauth_grants DROP COLUMN runner_name;
