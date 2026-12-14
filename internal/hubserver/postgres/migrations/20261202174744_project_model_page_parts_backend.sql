-- +goose Up
ALTER TABLE project_model_page_parts
    ADD COLUMN IF NOT EXISTS backend TEXT;

-- +goose Down
ALTER TABLE project_model_page_parts
    DROP COLUMN IF EXISTS backend;
