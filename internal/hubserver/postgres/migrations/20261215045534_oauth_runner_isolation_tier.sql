-- +goose Up
ALTER TABLE platform.oauth_grants
    ADD COLUMN runner_isolation_tier TEXT NOT NULL DEFAULT '' CHECK (runner_isolation_tier IN ('', 'sandbox', 'native-trusted'));

ALTER TABLE platform.oauth_device_requests
    ADD COLUMN runner_isolation_tier TEXT NOT NULL DEFAULT '' CHECK (runner_isolation_tier IN ('', 'sandbox', 'native-trusted')),
    ADD COLUMN runner_isolation_note TEXT NOT NULL DEFAULT '' CHECK (runner_isolation_note IN ('', 'platform', 'antigravity', 'opencode', 'backend'));

-- +goose Down
ALTER TABLE platform.oauth_device_requests
    DROP COLUMN runner_isolation_note,
    DROP COLUMN runner_isolation_tier;

ALTER TABLE platform.oauth_grants
    DROP COLUMN runner_isolation_tier;
