-- +goose Up
ALTER TABLE platform.oauth_device_requests ADD COLUMN runner_name_edit BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE platform.oauth_device_requests DROP COLUMN runner_name_edit;
