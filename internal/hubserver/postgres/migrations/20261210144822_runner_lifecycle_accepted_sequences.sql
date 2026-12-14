-- +goose Up
ALTER TABLE runner_lifecycle_process_fences
 ADD COLUMN accepted_sequences int8multirange NOT NULL DEFAULT '{}'::int8multirange;

-- +goose Down
ALTER TABLE runner_lifecycle_process_fences
 DROP COLUMN accepted_sequences;
