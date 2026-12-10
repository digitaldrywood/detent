-- +goose Up
CREATE TABLE runner_change_sequences (
    organization_id text PRIMARY KEY,
    sequence bigint NOT NULL DEFAULT 0 CHECK (sequence >= 0),
    replay_floor bigint NOT NULL DEFAULT 0 CHECK (replay_floor >= 0 AND replay_floor <= sequence)
);

CREATE TABLE runner_change_deltas (
    organization_id text NOT NULL,
    sequence bigint NOT NULL CHECK (sequence > 0),
    runner_id text NOT NULL,
    connection_status text NOT NULL,
    routing_state text NOT NULL,
    occupied_slots integer NOT NULL CHECK (occupied_slots >= 0),
    configured_slots integer NOT NULL CHECK (configured_slots >= 0),
    verified_running_release text NOT NULL DEFAULT '',
    changed_fields text NOT NULL DEFAULT '',
    occurred_at timestamptz NOT NULL,
    PRIMARY KEY (organization_id, sequence)
);

CREATE INDEX runner_change_deltas_runner_seq_idx ON runner_change_deltas (organization_id, runner_id, sequence);

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE runner_change_sequences OWNER TO detent_migration;
    REVOKE ALL ON runner_change_sequences FROM PUBLIC, detent_platform;
    GRANT SELECT, INSERT, UPDATE, DELETE ON runner_change_sequences TO detent_runtime;
    ALTER TABLE runner_change_sequences ENABLE ROW LEVEL SECURITY;
    ALTER TABLE runner_change_sequences FORCE ROW LEVEL SECURITY;
    CREATE POLICY tenant_isolation ON runner_change_sequences TO detent_runtime, detent_migration
        USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
        WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));

    ALTER TABLE runner_change_deltas OWNER TO detent_migration;
    REVOKE ALL ON runner_change_deltas FROM PUBLIC, detent_platform;
    GRANT SELECT, INSERT, UPDATE, DELETE ON runner_change_deltas TO detent_runtime;
    ALTER TABLE runner_change_deltas ENABLE ROW LEVEL SECURITY;
    ALTER TABLE runner_change_deltas FORCE ROW LEVEL SECURITY;
    CREATE POLICY tenant_isolation ON runner_change_deltas TO detent_runtime, detent_migration
        USING (organization_id = NULLIF(current_setting('detent.organization_id', true), ''))
        WITH CHECK (organization_id = NULLIF(current_setting('detent.organization_id', true), ''));
END $$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE runner_change_deltas;
DROP TABLE runner_change_sequences;
