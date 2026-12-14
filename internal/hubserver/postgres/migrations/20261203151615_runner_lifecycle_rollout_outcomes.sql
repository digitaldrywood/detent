-- +goose Up
ALTER TABLE runner_lifecycle ADD COLUMN rollout_restarting boolean NOT NULL DEFAULT false;
ALTER TABLE runner_lifecycle DROP COLUMN rollout_activation_id;
ALTER TABLE runner_update_pauses DROP CONSTRAINT runner_update_pause_supervisor_check,
 DROP COLUMN activation_id, DROP COLUMN supervisor_credential_id, DROP COLUMN supervisor_reported_at;
ALTER TABLE runner_update_pauses RENAME COLUMN supervisor_failed_starts TO failed_starts;
ALTER TABLE runner_update_pauses ADD CHECK (failed_starts=0 OR failed_starts>=3);

-- +goose Down
ALTER TABLE runner_update_pauses DROP CONSTRAINT runner_update_pauses_failed_starts_check;
ALTER TABLE runner_update_pauses RENAME COLUMN failed_starts TO supervisor_failed_starts;
ALTER TABLE runner_update_pauses NO FORCE ROW LEVEL SECURITY;
UPDATE runner_update_pauses SET supervisor_failed_starts=0 WHERE supervisor_failed_starts<>0;
ALTER TABLE runner_update_pauses FORCE ROW LEVEL SECURITY;
ALTER TABLE runner_update_pauses
 ADD COLUMN activation_id text NOT NULL DEFAULT '',
 ADD COLUMN supervisor_credential_id text NOT NULL DEFAULT '',
 ADD COLUMN supervisor_reported_at timestamptz,
 ADD CONSTRAINT runner_update_pause_supervisor_check CHECK (
  (activation_id='' AND supervisor_credential_id='' AND supervisor_failed_starts=0 AND supervisor_reported_at IS NULL)
  OR (activation_id<>'' AND supervisor_credential_id<>'' AND (supervisor_failed_starts=0 OR supervisor_failed_starts>=3)
   AND supervisor_reported_at IS NOT NULL)
 );
ALTER TABLE runner_lifecycle ADD COLUMN rollout_activation_id text NOT NULL DEFAULT '';
ALTER TABLE runner_lifecycle DROP COLUMN rollout_restarting;
