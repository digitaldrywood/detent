-- +goose Up
ALTER TABLE runner_lifecycle
 ADD COLUMN coalesced_digest text NOT NULL DEFAULT '',
 ADD COLUMN rollout_generation bigint NOT NULL DEFAULT 0 CHECK (rollout_generation >= 0);

ALTER TABLE runner_lifecycle_transitions
 ADD COLUMN coalesced_through_sequence bigint NOT NULL DEFAULT 0 CHECK (coalesced_through_sequence >= 0),
 ADD COLUMN coalesced_digest text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE runner_lifecycle_transitions
 DROP COLUMN coalesced_digest,
 DROP COLUMN coalesced_through_sequence;

ALTER TABLE runner_lifecycle
 DROP COLUMN rollout_generation,
 DROP COLUMN coalesced_digest;
