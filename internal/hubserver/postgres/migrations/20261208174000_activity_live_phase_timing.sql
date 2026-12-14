-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
ALTER TABLE report_event_facts
    ADD COLUMN IF NOT EXISTS runtime_phase text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS phase_started_at timestamptz,
    ADD COLUMN IF NOT EXISTS phases_dropped integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS phase_timing_live text NOT NULL DEFAULT '';
GRANT UPDATE (runtime_phase,phase_started_at,phases_dropped,phase_timing_live) ON report_event_facts TO detent_runtime,detent_platform;
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
REVOKE UPDATE (runtime_phase,phase_started_at,phases_dropped,phase_timing_live) ON report_event_facts FROM detent_runtime,detent_platform;
ALTER TABLE report_event_facts
    DROP COLUMN IF EXISTS phase_timing_live,
    DROP COLUMN IF EXISTS phases_dropped,
    DROP COLUMN IF EXISTS phase_started_at,
    DROP COLUMN IF EXISTS runtime_phase;
RESET lock_timeout;
