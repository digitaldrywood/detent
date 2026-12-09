-- +goose Up
ALTER TABLE runner_identities
 ADD COLUMN evicted_prestart_refused_through bigint NOT NULL DEFAULT 0 CHECK (evicted_prestart_refused_through >= 0);
ALTER TABLE runner_lifecycle_transitions
 ADD COLUMN pre_start_refusal boolean NOT NULL DEFAULT false CHECK (NOT pre_start_refusal OR refusal_slot IS NOT NULL);

-- +goose Down
ALTER TABLE runner_lifecycle_transitions
 DROP COLUMN pre_start_refusal;
ALTER TABLE runner_identities
 DROP COLUMN evicted_prestart_refused_through;
